package propose

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-workkit/bot-approval/card"
	actiondefs "github.com/ai-workkit/bot-approval/defs"
	"github.com/ai-workkit/bot-approval/signature"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/registry"
	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/wltoken"
)

const (
	muteAlert = `actions: [create_issue, mute_alert]
triggers: [{source: schedule, name: daily, cron: "0 9 * * *", timezone: UTC, missed_run: skip}]
output: {publish: none}
`
	workBot = `actions: [create_issue]
triggers: [{source: slack, app: chat, events: [app_mention], filter: {channels: [config.rooms]}}]
output: {publish: origin, max_chars: 200, link_hosts: []}
`
	reviewBot = `actions: [post_review_comment]
triggers: [{source: github, events: [pull_request.opened], filter: {repositories: [config.repositories]}}]
output: {publish: none}
`
	common = `owner: platform-team
tier: domain
enabled: true
kind: handler
entry: test
models: []
tools: []
data_scope: internal
budget: {max_concurrency: 1, max_runs_per_day: 1, max_tokens_per_run: 0, timeout: 2m, max_cost_per_day: 0}
`
	proposal1 = "p-0123456789abcdef0123456789abcdef"
)

func index(t *testing.T) *dispatch.Index {
	t.Helper()
	dir := t.TempDir()
	write := func(path, text string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bots, settings := filepath.Join(dir, "bots"), filepath.Join(dir, "settings.json")
	write(filepath.Join(bots, "runtime.yaml"), "max_total_concurrency: 64\ninternal_providers: []\n")
	write(settings, `{"slack_apps": {"chat": "A0CHAT"}, "values": {"rooms": ["C0ROOM"], "repositories": ["example-org/example-repo"]}}`)
	for id, text := range map[string]string{"ops-board": muteAlert, "work-bot": workBot, "review-bot": reviewBot} {
		write(filepath.Join(bots, id, "bot.yaml"), "id: "+id+"\n"+common+text)
	}
	defs, err := dispatch.OpenDefinitions(bots, settings)
	if err != nil {
		t.Fatal(err)
	}
	return defs.Index()
}

// job은 사람이 부른 실행의 작업이다.
func job(x *dispatch.Index, botID string) task.Task {
	now := time.Now().UTC().Truncate(time.Second)
	return task.Task{
		TaskID: botID + ":slack:Ev1", BotID: botID, BotVersion: x.Version(botID), Trigger: task.TriggerHuman, DataScope: "internal",
		OnBehalfOf:  "slack:T0/U0ALICE",
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		EventRef:    task.EventRef{Source: "slack", Tenant: "T0", Type: "app_mention", DedupeKey: "Ev1", ReceivedAt: now, InboxID: 1},
		Input:       &task.Input{BodyRole: "data", BodyOrigin: "slack_event", Body: []byte("{}")},
		Deadline:    now.Add(10 * time.Minute),
		Budget:      task.Budget{TimeoutSeconds: 120},
	}
}

func daily(x *dispatch.Index) task.Task {
	t := job(x, "ops-board")
	at := t.EventRef.ReceivedAt
	t.Trigger, t.OnBehalfOf, t.Input = task.TriggerSchedule, "", nil
	t.EventRef = task.EventRef{Source: "schedule", Type: "daily", DedupeKey: "daily:" + at.Format(time.RFC3339), ReceivedAt: at}
	t.TaskID = "ops-board:schedule:" + t.EventRef.DedupeKey
	return t
}

func issue() handler.ProposedAction {
	return handler.ProposedAction{
		Action: "create_issue", Reason: "p95 3초", EvidenceRefs: []string{"alert:1"},
		Params: map[string]any{
			"tracker": "github", "container": "example-org/example-repo", "title": "느린 엔드포인트", "body": "body.md",
			"labels": []any{"p1"}, "dedupe_key": "slow:1", "evidence": "alert:1",
		},
		Attachments: []handler.Attachment{{Name: "body.md", Content: []byte("본문")}},
	}
}

func mute() handler.ProposedAction {
	return handler.ProposedAction{Action: "mute_alert", Reason: "배포 중", EvidenceRefs: []string{"alert:1"}, Params: map[string]any{
		"alert": "alert:1", "matchers": []any{"service=api"}, "duration": float64(3600), "reason": "배포",
	}}
}

// gate는 온톨로지와 승인 게이트가 접수한 제안에 주는 응답을 만든다. version이 비면 그 액션의 첫 정의를 쓴다.
func gate(t *testing.T, p handler.ProposedAction, version string) map[string]any {
	t.Helper()
	return gateTemplate(t, p, version, signature.CardTemplate)
}

func gateTemplate(t *testing.T, p handler.ProposedAction, version string, template int64) map[string]any {
	t.Helper()
	var files []struct {
		ID, Version, Description, Risk string
		Parameters                     []signature.ParamDef
		Target                         struct{ Param string }
		Revert                         struct{ Kind, Action string }
	}
	if err := json.Unmarshal(actiondefs.ActionsJSON, &files, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.ID != p.Action || version != "" && f.Version != version {
			continue
		}
		data, err := json.Marshal(p.Params)
		if err != nil {
			t.Fatal(err)
		}
		var params signature.Params
		if err := json.Unmarshal(data, &params); err != nil {
			t.Fatal(err)
		}
		in := signature.CardInput{Target: p.Params[f.Target.Param].(string), Reason: p.Reason, Params: params}
		for _, a := range p.Attachments {
			sum := sha256.Sum256(a.Content)
			in.Attachments = append(in.Attachments, signature.Attachment{Name: a.Name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(a.Content))})
		}
		content, err := signature.NewCard(signature.ActionDef{
			Action: f.ID, Version: f.Version, Description: f.Description, Risk: f.Risk,
			RevertKind: f.Revert.Kind, RevertAction: f.Revert.Action, Params: f.Parameters,
		}, in)
		if err != nil {
			t.Fatal(err)
		}
		content.Template = template
		sum, err := content.SHA256()
		if err != nil {
			t.Fatal(err)
		}
		expires := time.Now().Add(time.Hour)
		message, err := card.New(content, card.View{ProposalID: proposal1, RequestedBy: "bot:work-bot", Required: 1, ExpiresAt: expires})
		if err != nil {
			t.Fatal(err)
		}
		return map[string]any{"proposal_id": proposal1, "status": "pending", "expires_at": expires.Unix(), "card_sha256": sum, "message": message}
	}
	t.Fatalf("정의에 없는 액션 %s@%s", p.Action, version)
	return nil
}

type received struct {
	token, traceParent, path string
	body                     map[string]any
}

// ontology는 answers를 차례로 돌려주는 가짜 제안 API다. 마지막 응답은 되풀이한다.
type ontology struct {
	*httptest.Server
	mu   sync.Mutex
	seen []received
}

type answer struct {
	status int
	body   any
}

func serve(t *testing.T, answers ...answer) *ontology {
	t.Helper()
	o := &ontology{}
	o.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		defer o.mu.Unlock()
		got := received{r.Header.Get("Authorization"), r.Header.Get("traceparent"), r.Method + " " + r.URL.Path, nil}
		data, err := io.ReadAll(r.Body)
		if err == nil {
			err = json.Unmarshal(data, &got.body)
		}
		if err != nil {
			t.Error(err)
		}
		a := answers[min(len(o.seen), len(answers)-1)]
		o.seen = append(o.seen, got)
		if a.status == http.StatusTemporaryRedirect {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(a.status)
		if text, ok := a.body.(string); ok {
			_, _ = io.WriteString(w, text)
			return
		}
		if err := json.MarshalWrite(w, a.body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(o.Close)
	return o
}

// histories는 실행 id마다 이벤트를 준다.
type histories map[string][]*historypb.HistoryEvent

type iterator struct{ events []*historypb.HistoryEvent }

func (i *iterator) HasNext() bool { return len(i.events) > 0 }
func (i *iterator) Next() (*historypb.HistoryEvent, error) {
	if len(i.events) == 0 {
		return nil, errors.New("실행 기록이 없음")
	}
	e := i.events[0]
	i.events = i.events[1:]
	return e, nil
}

func (h histories) GetWorkflowHistory(_ context.Context, id, run string, _ bool, _ enums.HistoryEventFilterType) client.HistoryEventIterator {
	return &iterator{h[id+"/"+run]}
}

func payloads(t *testing.T, v ...any) *commonpb.Payloads {
	t.Helper()
	p, err := converter.GetDefaultDataConverter().ToPayloads(v...)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func began(a *historypb.WorkflowExecutionStartedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{EventId: 1, Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{WorkflowExecutionStartedEventAttributes: a}}
}

// ran은 name 활동을 queue로 보내 result를 받은 이벤트 둘이다.
func ran(t *testing.T, id int64, name, queue string, result task.Task) []*historypb.HistoryEvent {
	t.Helper()
	return []*historypb.HistoryEvent{
		{EventId: id, Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
			ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{
				ActivityType: &commonpb.ActivityType{Name: name}, TaskQueue: &taskqueuepb.TaskQueue{Name: queue},
			}}},
		{EventId: id + 1, Attributes: &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{
			ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: id, Result: payloads(t, result)},
		}},
	}
}

type fixture struct {
	*Submitter
	verifier *wltoken.Verifier
	info     activity.Info
}

// newFixture는 j의 실행 하나가 부르는 활동을 만든다.
func newFixture(t *testing.T, x *dispatch.Index, j task.Task, url string) *fixture {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := wltoken.NewSigner([]byte(base64.StdEncoding.EncodeToString(private)), &registry.Registry{})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := wltoken.NewVerifier(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public}), wltoken.Audience)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{
		Ontology: signedhttp.Config{URL: url}, Signer: signer, Payloads: converter.GetDefaultDataConverter(),
		History:  histories{j.TaskID + "/run-1": {began(&historypb.WorkflowExecutionStartedEventAttributes{Input: payloads(t, j)})}},
		Index:    func() *dispatch.Index { return x },
		Approval: func(context.Context, string, []string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{s, verifier, activity.Info{
		WorkflowExecution: workflow.Execution{ID: j.TaskID, RunID: "run-1"}, ScheduledTime: time.Now(),
	}}
}

func (f *fixture) run(t *testing.T, p handler.ProposedAction) (Receipt, error) {
	t.Helper()
	return f.submit(t.Context(), f.info, p)
}

func wantError(t *testing.T, err error, kind string, retry bool) {
	t.Helper()
	got, ok := errors.AsType[*temporal.ApplicationError](err)
	if !ok || got.Type() != kind || got.NonRetryable() == retry {
		t.Errorf("오류 %v, 기대값은 종류 %s, 재시도 %v", err, kind, retry)
	}
}

// 봇, 버전, 요청자, trace는 실행 기록의 작업에서, 나머지는 제안에서만 나온다.
func TestSubmit_Pending(t *testing.T) {
	x := index(t)
	j := job(x, "work-bot")
	o := serve(t, answer{200, gate(t, issue(), "")})
	f := newFixture(t, x, j, o.URL)
	r, err := f.run(t, issue())
	if err != nil {
		t.Fatal(err)
	}
	if len(o.seen) != 1 || o.seen[0].path != "POST /v1/proposals" || o.seen[0].traceParent != j.TraceParent {
		t.Fatalf("요청 %+v", o.seen)
	}
	compact, _ := strings.CutPrefix(o.seen[0].token, "Bearer ")
	claims, err := f.verifier.Verify(compact, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if claims.Subject != "bot:work-bot" || claims.OnBehalfOf != j.OnBehalfOf || claims.BotVersion != j.BotVersion ||
		claims.Scope != wltoken.ScopePropose || !slices.Equal(claims.Actions, []string{"create_issue"}) || claims.TraceID != "0af7651916cd43dd8448eb211c80319c" {
		t.Errorf("claim %+v", claims)
	}
	if left := time.Until(time.Unix(claims.ExpiresAt, 0)); left > 2*time.Minute {
		t.Errorf("남은 시간 %v가 실행의 timeout보다 김", left)
	}
	p := issue()
	want := map[string]any{
		"action": p.Action, "params": p.Params, "reason": p.Reason, "evidence_refs": []any{"alert:1"},
		"attachments": []any{map[string]any{"name": "body.md", "content": base64.StdEncoding.EncodeToString([]byte("본문"))}},
	}
	if !reflect.DeepEqual(o.seen[0].body, want) {
		t.Errorf("본문 %v\n기대값 %v", o.seen[0].body, want)
	}
	if r.ProposalID != proposal1 || r.Status != StatusPending || r.Refusal != "" || time.Until(r.ExpiresAt) < 50*time.Minute || r.Card == nil {
		t.Fatalf("결과 %+v", r)
	}
	if c := r.Card; c.Task.TaskID != j.TaskID || c.ProposalID != proposal1 || c.TypeVersion != "6aa4853a8d67f1db" || c.Target != "example-org/example-repo" {
		t.Errorf("카드 %+v", c)
	}
	if text := fmt.Sprintf("%+v", r); strings.Contains(text, compact) {
		t.Error("결과에 토큰이 있음")
	}
}

// 정의 버전이 둘인 액션은 접수된 카드의 해시로 버전을 고른다.
func TestSubmit_PicksVersion(t *testing.T) {
	x := index(t)
	var files []struct{ ID, Version string }
	if err := json.Unmarshal(actiondefs.ActionsJSON, &files, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	versions := 0
	for _, f := range files {
		if f.ID != "mute_alert" {
			continue
		}
		versions++
		o := serve(t, answer{200, gate(t, mute(), f.Version)})
		r, err := newFixture(t, x, job(x, "ops-board"), o.URL).run(t, mute())
		if err != nil || r.Card.TypeVersion != f.Version {
			t.Errorf("%s: %+v %v", f.Version, r, err)
		}
	}
	if versions != 2 {
		t.Errorf("mute_alert의 정의 %d개, 이 테스트는 둘이어야 뜻이 있음", versions)
	}
}

// 거절 이유를 고르는 카드도 게시기에 그대로 넘긴다.
func TestSubmit_RejectReasonCard(t *testing.T) {
	x := index(t)
	f := newFixture(t, x, job(x, "work-bot"), serve(t, answer{200, gateTemplate(t, issue(), "", signature.CardTemplateReasons)}).URL)
	got, err := f.run(t, issue())
	if err != nil || got.Card == nil {
		t.Fatalf("%+v %v", got, err)
	}
	blocks := got.Card.Message.Blocks
	if menu := blocks[len(blocks)-1].Elements[1]; len(menu.Options) != 6 || got.Card.TypeVersion == "" {
		t.Errorf("카드 %+v", got.Card)
	}
}

// 온톨로지에 보내지 않고 거부한다.
func TestSubmit_RefusesBeforeSending(t *testing.T) {
	x := index(t)
	review := handler.ProposedAction{Action: "post_review_comment", Reason: "리뷰"}
	other := issue()
	other.Action = "close_issue"
	for name, c := range map[string]struct {
		bot  string
		p    handler.ProposedAction
		want string
	}{
		"정의에 없는 액션":     {"work-bot", other, RefusalAction},
		"다른 봇의 액션":      {"work-bot", review, RefusalAction},
		"무승인 권한을 회수한 봇": {"review-bot", review, RefusalRevoked},
	} {
		t.Run(name, func(t *testing.T) {
			o := serve(t, answer{500, "{}"})
			f := newFixture(t, x, job(x, c.bot), o.URL)
			f.config.Approval = func(_ context.Context, bot string, approvers []string) error {
				if bot != c.bot || approvers != nil {
					t.Errorf("봇 %s, 승인자 %v", bot, approvers)
				}
				return task.ErrNotApproved
			}
			r, err := f.run(t, c.p)
			if err != nil || !reflect.DeepEqual(r, Receipt{Status: StatusRefused, Refusal: c.want}) || len(o.seen) != 0 {
				t.Errorf("%+v, %v, 요청 %d건", r, err, len(o.seen))
			}
		})
	}
	// 사람이 승인하는 액션은 권한을 회수한 봇도 낼 수 있다.
	f := newFixture(t, x, job(x, "work-bot"), serve(t, answer{200, gate(t, issue(), "")}).URL)
	f.config.Approval = func(context.Context, string, []string) error { return task.ErrNotApproved }
	if r, err := f.run(t, issue()); err != nil || r.Status != StatusPending {
		t.Errorf("%+v, %v", r, err)
	}
}

func TestSubmit_Answers(t *testing.T) {
	x := index(t)
	tampered, foreign, extra := gate(t, issue(), ""), gate(t, issue(), ""), gate(t, issue(), "")
	tampered["card_sha256"] = strings.Repeat("0", 64)
	foreign["proposal_id"] = "p-1"
	extra["message"] = map[string]any{"text": "x", "blocks": []any{}, "metadata": "숨은 값"}
	refused := func(code, reason string) map[string]any {
		return map[string]any{"code": "proposal_refused", "proposal_id": proposal1, "refusal": code, "reason": reason}
	}
	state := func(status string) map[string]any {
		return map[string]any{"proposal_id": proposal1, "status": status, "expires_at": 1893456000}
	}
	for name, c := range map[string]struct {
		answer
		refusal, status string
		kind            string
		retry           bool
	}{
		"검증 거부":         {answer{422, refused("validation:not_duplicate", "제목이 같음")}, "validation:not_duplicate", StatusRefused, "", false},
		"상한 거부":         {answer{422, refused("limit:per_day", "")}, "limit:per_day", StatusRefused, "", false},
		"게이트 거부":        {answer{422, refused("gate:bound_sha_unsupported", "")}, "gate:bound_sha_unsupported", StatusRefused, "", false},
		"그사이 승인":        {answer{200, state("approved")}, "", StatusApproved, "", false},
		"그사이 거절":        {answer{200, state("rejected")}, "", StatusRejected, "", false},
		"그사이 만료":        {answer{200, state("expired")}, "", StatusExpired, "", false},
		"형식이 다른 거부 코드":  {answer{422, refused("이유 문구", "")}, "", "", ErrTypeAnswer, false},
		"모르는 상태":        {answer{200, state("done")}, "", "", ErrTypeAnswer, false},
		"틀린 제안 id":      {answer{200, foreign}, "", "", ErrTypeAnswer, false},
		"내용이 다른 카드":     {answer{200, tampered}, "", "", ErrTypeAnswer, false},
		"모르는 필드가 있는 카드": {answer{200, extra}, "", "", ErrTypeAnswer, false},
		"JSON이 아님":      {answer{200, "<html>"}, "", "", ErrTypeAnswer, false},
		"모르는 422":       {answer{422, map[string]any{"code": "other"}}, "", "", ErrTypeRequest, false},
		"닫힌 제안":         {answer{409, map[string]any{"code": "proposal_closed"}}, "", "", ErrTypeRequest, false},
		"제안할 수 없는 봇":    {answer{403, map[string]any{"code": "not_proposer"}}, "", "", ErrTypeRequest, false},
		"리다이렉트":         {answer{307, "{}"}, "", "", ErrTypeRequest, false},
		"접수 못 함":        {answer{503, map[string]any{"code": "proposal_unavailable"}}, "", "", ErrTypeUnavailable, true},
		"너무 잦음":         {answer{429, "{}"}, "", "", ErrTypeUnavailable, true},
	} {
		t.Run(name, func(t *testing.T) {
			o := serve(t, c.answer)
			r, err := newFixture(t, x, job(x, "work-bot"), o.URL).run(t, issue())
			if len(o.seen) != 1 {
				t.Fatalf("요청 %d건", len(o.seen))
			}
			if c.kind != "" {
				wantError(t, err, c.kind, c.retry)
				return
			}
			if err != nil || r.ProposalID != proposal1 || r.Status != c.status || r.Refusal != c.refusal || r.Card != nil {
				t.Errorf("%+v, %v", r, err)
			}
		})
	}
}

// 응답을 받지 못해 다시 보내도 온톨로지가 제안 ID를 정하는 값은 같다.
func TestSubmit_RetrySendsSame(t *testing.T) {
	x := index(t)
	o := serve(t, answer{503, map[string]any{"code": "proposal_unavailable"}}, answer{200, gate(t, issue(), "")})
	f := newFixture(t, x, job(x, "work-bot"), o.URL)
	_, err := f.run(t, issue())
	wantError(t, err, ErrTypeUnavailable, true)
	if _, err := f.run(t, issue()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(o.seen[0].body, o.seen[1].body) || o.seen[0].traceParent != o.seen[1].traceParent {
		t.Errorf("두 요청이 다름: %+v", o.seen)
	}
}

// 오류 문구는 Temporal 기록과 워커 로그에 남는다.
func TestSubmit_ErrorsHideValues(t *testing.T) {
	x := index(t)
	for name, a := range map[string]answer{
		"코드 자리의 문구": {400, map[string]any{"code": "제목이 느린 엔드포인트", "reason": "느린 엔드포인트"}},
		"이유 문구":     {400, map[string]any{"code": "bad_request", "reason": "느린 엔드포인트"}},
		"닿지 않음":     {},
	} {
		o := serve(t, a)
		if a.status == 0 {
			o.Close()
		}
		_, err := newFixture(t, x, job(x, "work-bot"), o.URL).run(t, issue())
		if err == nil {
			t.Fatalf("%s: 오류가 아님", name)
		}
		text := err.Error() + fmt.Sprintf("%+v", errors.Unwrap(err))
		if strings.Contains(text, "eyJ") || strings.Contains(text, "Bearer") || strings.Contains(text, "엔드포인트") {
			t.Errorf("%s: %s", name, text)
		}
	}
}

// 작업은 디스패처가 쓴 자리에서만 읽는다.
func TestTaskOf(t *testing.T) {
	x := index(t)
	event, planned := job(x, "work-bot"), daily(x)
	const id = "work-bot:slack:Ev1"
	type started = historypb.WorkflowExecutionStartedEventAttributes
	forged := event
	forged.OnBehalfOf = "slack:T0/U0ADMIN"
	forgedPlan := planned
	forgedPlan.BotID = "work-bot"
	for name, c := range map[string]struct {
		events histories
		id     string
		want   task.Task // 비면 거부
	}{
		"이벤트": {histories{id + "/run-1": {began(&started{Input: payloads(t, event)})}}, id, event},
		"예약": {histories{"ops-board:schedule:daily-1/run-1": append(
			append([]*historypb.HistoryEvent{began(&started{})}, ran(t, 5, schedule.Activity, "domain-platform-team", forgedPlan)...),
			ran(t, 9, schedule.Activity, schedule.TaskQueue, planned)...)}, "ops-board:schedule:daily-1", planned},
		"이어진 실행은 첫 실행의 입력": {histories{
			id + "/run-1": {began(&started{Input: payloads(t, forged), ContinuedExecutionRunId: "run-0", FirstExecutionRunId: "run-0"})},
			id + "/run-0": {began(&started{Input: payloads(t, event)})},
		}, id, event},
		"부모가 있는 실행": {histories{id + "/run-1": {began(&started{Input: payloads(t, event), ParentWorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "p"}})}}, id, task.Task{}},
		"다른 실행의 작업": {histories{"work-bot:slack:Ev2/run-1": {began(&started{Input: payloads(t, event)})}}, "work-bot:slack:Ev2", task.Task{}},
		"예약 활동을 봇의 큐에서 돌림": {histories{id + "/run-1": append(
			[]*historypb.HistoryEvent{began(&started{})}, ran(t, 5, schedule.Activity, "domain-platform-team", planned)...)}, id, task.Task{}},
		"디스패처 큐의 다른 활동": {histories{id + "/run-1": append(
			[]*historypb.HistoryEvent{began(&started{})}, ran(t, 5, Activity, schedule.TaskQueue, planned)...)}, id, task.Task{}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, x, event, "http://127.0.0.1:1")
			f.config.History = c.events
			got, err := f.taskOf(t.Context(), workflow.Execution{ID: c.id, RunID: "run-1"})
			if c.want.TaskID == "" {
				wantError(t, err, ErrTypeRun, false)
				return
			}
			if err != nil || got.TaskID != c.want.TaskID || got.BotID != c.want.BotID || got.OnBehalfOf != c.want.OnBehalfOf {
				t.Errorf("%+v, %v", got, err)
			}
		})
	}
}

func TestSubmit_Definition(t *testing.T) {
	x := index(t)
	old := job(x, "work-bot")
	old.BotVersion = "0000000000000000"
	o := serve(t, answer{500, "{}"})
	_, err := newFixture(t, x, old, o.URL).run(t, issue())
	wantError(t, err, ErrTypeVersion, true)

	f := newFixture(t, x, job(x, "work-bot"), o.URL)
	f.info.ScheduledTime = time.Now().Add(-3 * time.Minute) // 정의의 timeout은 2분
	_, err = f.run(t, issue())
	wantError(t, err, ErrTypeTimeout, false)
	if len(o.seen) != 0 {
		t.Errorf("요청 %d건", len(o.seen))
	}

	// Temporal 서버의 시계가 앞서도 낸다.
	f = newFixture(t, x, job(x, "work-bot"), serve(t, answer{200, gate(t, issue(), "")}).URL)
	f.info.ScheduledTime = time.Now().Add(5 * time.Second)
	if _, err := f.run(t, issue()); err != nil {
		t.Error(err)
	}

	_, err = (&Submitter{}).submit(t.Context(), activity.Info{}, issue())
	wantError(t, err, ErrTypeUnconfigured, false)
}

func TestNew_RejectsAddress(t *testing.T) {
	for _, url := range []string{"", "http://ontology.example.com", "https://user@ontology.example.com"} {
		if _, err := New(Config{Ontology: signedhttp.Config{URL: url}}); err == nil {
			t.Errorf("%q를 받음", url)
		}
	}
}
