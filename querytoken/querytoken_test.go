package querytoken

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/registry"
	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/wltoken"
)

const (
	botQueue   = "domain-platform-team"
	definition = `owner: platform-team
tier: domain
enabled: true
kind: handler
entry: test
triggers: [{source: schedule, name: daily, cron: "0 9 * * *", timezone: UTC, missed_run: skip}]
models: []
actions: []
output: {publish: none}
data_scope: internal
budget: {max_concurrency: 1, max_runs_per_day: 1, max_tokens_per_run: 0, timeout: 2m, max_cost_per_day: 0}
`
)

// index는 질의를 쓰는 봇 둘과 쓰지 않는 봇 하나의 색인이다.
func index(t *testing.T) *dispatch.Index {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"runtime.yaml": "max_total_concurrency: 9\ninternal_providers: []\n", "settings.json": `{"values": {}}`}
	for id, tools := range map[string]string{"work-bot": "[board_issues]", "slow-bot": "[slow_endpoints]", "plain-bot": "[]"} {
		files[id+"/bot.yaml"] = "id: " + id + "\ntools: " + tools + "\n" + definition
	}
	for name, text := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	defs, err := dispatch.OpenDefinitions(dir, filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	return defs.Index()
}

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

func payloads(t *testing.T, v any) *commonpb.Payloads {
	t.Helper()
	p, err := converter.GetDefaultDataConverter().ToPayloads(v)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type started = historypb.WorkflowExecutionStartedEventAttributes

func began(a *started) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{EventId: 1, Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{WorkflowExecutionStartedEventAttributes: a}}
}

// sent는 name 활동을 queue로 보낸 이벤트다.
func sent(id int64, name, queue string, at time.Time) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{EventId: id, EventTime: timestamppb.New(at), Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
		ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{
			ActivityType: &commonpb.ActivityType{Name: name}, TaskQueue: &taskqueuepb.TaskQueue{Name: queue},
		}}}
}

func done(t *testing.T, scheduled int64, result any) *historypb.HistoryEvent {
	t.Helper()
	return &historypb.HistoryEvent{EventId: scheduled + 1, Attributes: &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{
		ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: scheduled, Result: payloads(t, result)},
	}}
}

// newMinter는 실제 등록부와 새 서명 키로 발급하는 활동과 그 검증기다.
func newMinter(t *testing.T, x *dispatch.Index, h histories) (*Minter, *wltoken.Verifier) {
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
	known, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := wltoken.NewSigner([]byte(base64.StdEncoding.EncodeToString(private)), known)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := wltoken.NewVerifier(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public}), wltoken.Audience)
	if err != nil {
		t.Fatal(err)
	}
	return &Minter{signer, h, converter.GetDefaultDataConverter(), func() *dispatch.Index { return x }}, verifier
}

func info(id string) activity.Info {
	return activity.Info{WorkflowExecution: workflow.Execution{ID: id, RunID: "run-1"}, ScheduledTime: time.Now()}
}

func newKey(t *testing.T) hpke.PrivateKey {
	t.Helper()
	key, err := kem.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func wantError(t *testing.T, err error, kind string, retry bool) {
	t.Helper()
	got, ok := errors.AsType[*temporal.ApplicationError](err)
	if !ok || got.Type() != kind || got.NonRetryable() == retry {
		t.Errorf("오류 %v, 기대값은 종류 %s, 재시도 %v", err, kind, retry)
	}
}

// 봇, 버전, 요청자, 질의는 실행 기록과 디스패처의 정의에서만 정해진다.
func TestMint_ReadsRun(t *testing.T) {
	x := index(t)
	event := job(x, "work-bot")
	planned := job(x, "work-bot")
	planned.Trigger, planned.OnBehalfOf, planned.Input = task.TriggerSchedule, "", nil
	planned.EventRef = task.EventRef{Source: "schedule", Type: "daily", DedupeKey: "daily:1", ReceivedAt: planned.EventRef.ReceivedAt}
	const timer = "work-bot:schedule:daily-1"
	old, plain, slow := event, job(x, "plain-bot"), planned
	old.BotVersion = "0000000000000000"
	slow.BotID, slow.BotVersion = "slow-bot", x.Version("slow-bot")
	forged := event
	forged.OnBehalfOf = "slack:T0/U0ADMIN"
	now := time.Now()
	run := func(a *started, events ...*historypb.HistoryEvent) []*historypb.HistoryEvent {
		return append([]*historypb.HistoryEvent{began(a)}, events...)
	}
	call := sent(20, "handler.run", botQueue, now)
	scheduled := func(j task.Task) []*historypb.HistoryEvent {
		return run(&started{}, sent(5, schedule.Activity, schedule.TaskQueue, now), done(t, 5, j), call)
	}
	for name, c := range map[string]struct {
		id     string
		events histories
		want   *task.Task // nil이면 거부
		kind   string
		retry  bool
	}{
		"이벤트": {id: event.TaskID, want: &event, events: histories{event.TaskID + "/run-1": run(&started{Input: payloads(t, event)}, call)}},
		"예약":  {id: timer, want: &planned, events: histories{timer + "/run-1": scheduled(planned)}},
		"부모가 있는 실행": {id: event.TaskID, kind: ErrTypeRun, events: histories{event.TaskID + "/run-1": run(
			&started{Input: payloads(t, event), ParentWorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "p"}}, call)}},
		"다른 봇의 작업을 옮겨 넣은 실행": {id: "slow-bot:slack:Ev1", kind: ErrTypeRun,
			events: histories{"slow-bot:slack:Ev1/run-1": run(&started{Input: payloads(t, event)}, call)}},
		"같은 봇의 다른 실행에서 옮겨 넣은 작업": {id: "work-bot:slack:Ev2", kind: ErrTypeRun,
			events: histories{"work-bot:slack:Ev2/run-1": run(&started{Input: payloads(t, event)}, call)}},
		"다른 봇의 예약 작업": {id: timer, kind: ErrTypeRun, events: histories{timer + "/run-1": scheduled(slow)}},
		"모르는 정의 버전":   {id: event.TaskID, kind: ErrTypeVersion, retry: true, events: histories{event.TaskID + "/run-1": run(&started{Input: payloads(t, old)}, call)}},
		"질의를 쓰지 않는 봇": {id: plain.TaskID, kind: ErrTypeRun, events: histories{plain.TaskID + "/run-1": run(&started{Input: payloads(t, plain)}, call)}},
		"봇의 활동 전":     {id: event.TaskID, kind: ErrTypeRun, events: histories{event.TaskID + "/run-1": run(&started{Input: payloads(t, event)})}},
		"봇의 활동이 끝나고 이어진 실행": {id: event.TaskID, kind: ErrTypeRun, events: histories{
			event.TaskID + "/run-1": run(&started{Input: payloads(t, forged), ContinuedExecutionRunId: "run-0", FirstExecutionRunId: "run-0"}),
			event.TaskID + "/run-0": run(&started{Input: payloads(t, event)}, call)}},
	} {
		t.Run(name, func(t *testing.T) {
			m, verifier := newMinter(t, x, c.events)
			key := newKey(t)
			sealed, err := m.mint(t.Context(), info(c.id), key.PublicKey().Bytes())
			if c.want == nil {
				wantError(t, err, c.kind, c.retry)
				if sealed != nil {
					t.Error("거부하며 값을 돌려줌")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			compact, err := hpke.Open(key, kdf, aead, binding(info(c.id).WorkflowExecution, c.want.BotID), sealed)
			if err != nil {
				t.Fatal(err)
			}
			claims, err := verifier.Verify(string(compact), time.Now())
			if err != nil || claims.Scope != wltoken.ScopeQuery || !slices.Equal(claims.Queries, []string{"board-issues"}) || claims.Actions != nil ||
				claims.Subject != "bot:work-bot" || claims.OnBehalfOf != c.want.OnBehalfOf || claims.BotVersion != c.want.BotVersion {
				t.Errorf("claim %+v, %v", claims, err)
			}
			if bytes.Contains(sealed, compact) {
				t.Error("감싼 값에 토큰이 그대로 있음")
			}
		})
	}
}

// 만료는 봇의 활동을 처음 부른 때부터 센다. 나중에 다시 부탁하거나 활동을 한 번 더 불러도 늦어지지 않는다.
func TestMint_ExpiryDoesNotMove(t *testing.T) {
	x := index(t)
	j := job(x, "work-bot")
	for name, c := range map[string]struct {
		ago  time.Duration
		over bool
	}{"도는 중": {90 * time.Second, false}, "시간이 끝남": {121 * time.Second, true}, "서버의 시계가 앞섬": {-time.Minute, false}} {
		first := time.Now().Add(-c.ago)
		m, verifier := newMinter(t, x, histories{j.TaskID + "/run-1": {
			began(&started{Input: payloads(t, j)}), sent(3, schedule.Activity, schedule.TaskQueue, first.Add(-time.Minute)), sent(5, "handler.run", botQueue, first), sent(20, "handler.resume", botQueue, time.Now()),
		}})
		key := newKey(t)
		again := info(j.TaskID)
		again.Attempt, again.ScheduledTime = 3, time.Now()
		sealed, err := m.mint(t.Context(), again, key.PublicKey().Bytes())
		if c.over {
			wantError(t, err, ErrTypeTimeout, false)
			continue
		}
		if err != nil {
			t.Fatal(name, err)
		}
		compact, err := hpke.Open(key, kdf, aead, binding(again.WorkflowExecution, j.BotID), sealed)
		if err != nil {
			t.Fatal(name, err)
		}
		claims, err := verifier.Verify(string(compact), time.Now())
		if latest := min(first.Unix(), time.Now().Unix()) + 120; err != nil || claims.ExpiresAt > latest || claims.ExpiresAt < latest-2 {
			t.Errorf("%s: 만료 %d, 기대값 %d, %v", name, claims.ExpiresAt, latest, err)
		}
	}
}

func TestMint_Refuses(t *testing.T) {
	x := index(t)
	j := job(x, "work-bot")
	h := histories{j.TaskID + "/run-1": {began(&started{Input: payloads(t, j)}), sent(5, "handler.run", botQueue, time.Now())}}
	m, _ := newMinter(t, x, h)
	key := newKey(t).PublicKey().Bytes()
	_, err := new(Minter).mint(t.Context(), info(j.TaskID), key)
	wantError(t, err, ErrTypeUnconfigured, false)
	for _, wrong := range [][]byte{nil, key[:31]} {
		_, err = m.mint(t.Context(), info(j.TaskID), wrong)
		wantError(t, err, ErrTypeRequest, false)
	}
	for _, kind := range []string{"agent", "external"} {
		x.Bot("work-bot").Kind = kind
		_, err = m.mint(t.Context(), info(j.TaskID), key)
		wantError(t, err, ErrTypeRun, false)
	}
}

// updates는 Update를 바로 answer로 넘긴다.
type updates struct {
	answer func(o client.UpdateWorkflowOptions) ([]byte, error)
	got    client.UpdateWorkflowOptions
}

type answered struct {
	client.WorkflowUpdateHandle
	sealed []byte
	err    error
}

func (a answered) Get(_ context.Context, to any) error {
	if a.err == nil {
		*to.(*[]byte) = a.sealed
	}
	return a.err
}

func (u *updates) UpdateWorkflow(_ context.Context, o client.UpdateWorkflowOptions) (client.WorkflowUpdateHandle, error) {
	u.got = o
	sealed, err := u.answer(o)
	return answered{sealed: sealed, err: err}, nil
}

// ask는 활동 안에서 토큰을 한 번 부탁한다. 로그도 함께 돌려준다.
func ask(t *testing.T, u *updates, j task.Task) (compact string, err error) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	activityOf := func(ctx context.Context) error {
		token, err := Ask(u)(ctx, j)
		compact = token.Compact()
		return err
	}
	env.RegisterActivity(activityOf)
	_, err = env.ExecuteActivity(activityOf)
	return compact, err
}

// 받는 쪽은 자기 실행의 것으로 감싼 토큰만 푼다.
func TestAsk_OpensOnlyOwn(t *testing.T) {
	j := job(index(t), "work-bot")
	const token = "aaaa.bbbb.cccc"
	sealFor := func(text string, change func(run *workflow.Execution, bot *string, key *hpke.PublicKey)) func(client.UpdateWorkflowOptions) ([]byte, error) {
		return func(o client.UpdateWorkflowOptions) ([]byte, error) {
			key, err := kem.NewPublicKey(o.Args[0].([]byte))
			if err != nil {
				return nil, err
			}
			run, bot := workflow.Execution{ID: o.WorkflowID, RunID: o.RunID}, j.BotID
			change(&run, &bot, &key)
			return hpke.Seal(key, kdf, aead, binding(run, bot), []byte(text))
		}
	}
	same := func(*workflow.Execution, *string, *hpke.PublicKey) {}
	u := &updates{answer: sealFor(token, same)}
	got, err := ask(t, u, j)
	if err != nil || got != token {
		t.Errorf("받은 토큰 %q, %v", got, err)
	}
	if u.got.UpdateName != Update || u.got.RunID == "" || len(u.got.Args) != 1 {
		t.Errorf("보낸 Update %+v", u.got)
	}
	first := u.got.Args[0].([]byte)
	if _, err := ask(t, u, j); err != nil || bytes.Equal(first, u.got.Args[0].([]byte)) {
		t.Errorf("다시 부탁하며 같은 키를 씀, %v", err)
	}
	for name, answer := range map[string]func(client.UpdateWorkflowOptions) ([]byte, error){
		"다른 실행":     sealFor(token, func(run *workflow.Execution, _ *string, _ *hpke.PublicKey) { run.RunID = "other" }),
		"다른 워크플로":   sealFor(token, func(run *workflow.Execution, _ *string, _ *hpke.PublicKey) { run.ID = "other" }),
		"다른 봇":      sealFor(token, func(_ *workflow.Execution, bot *string, _ *hpke.PublicKey) { *bot = "slow-bot" }),
		"다른 키":      sealFor(token, func(_ *workflow.Execution, _ *string, key *hpke.PublicKey) { *key = newKey(t).PublicKey() }),
		"감싸지 않은 토큰": func(client.UpdateWorkflowOptions) ([]byte, error) { return []byte(token), nil },
		"토큰이 아닌 값":  sealFor("secret text\n", same),
	} {
		got, err := ask(t, &updates{answer: answer}, j)
		if err == nil || got != "" || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "secret text") {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

// 디스패처의 오류는 종류와 재시도 여부가 그대로 봇의 활동에 닿는다.
func TestServe(t *testing.T) {
	for name, c := range map[string]struct {
		key    []byte
		mint   error
		at     time.Duration
		reject bool
		kind   string
	}{
		"받음":       {key: newKey(t).PublicKey().Bytes(), at: time.Second},
		"거부":       {key: newKey(t).PublicKey().Bytes(), at: time.Second, mint: fail(ErrTypeUnconfigured, "꺼짐"), kind: ErrTypeUnconfigured},
		"키가 아님":    {key: []byte("x"), at: time.Second, reject: true, kind: ErrTypeRequest},
		"활동이 끝난 뒤": {key: newKey(t).PublicKey().Bytes(), at: time.Minute, reject: true, kind: ErrTypeClosed},
	} {
		t.Run(name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			var queue string
			env.RegisterActivityWithOptions(func(ctx context.Context, key []byte) ([]byte, error) {
				queue = activity.GetInfo(ctx).TaskQueue
				return []byte("sealed"), c.mint
			}, activity.RegisterOptions{Name: Activity})
			var rejected bool
			var sealed any
			var failed error
			env.RegisterDelayedCallback(func() {
				env.UpdateWorkflow(Update, "", &testsuite.TestUpdateCallback{
					OnAccept:   func() {},
					OnReject:   func(err error) { rejected, failed = true, err },
					OnComplete: func(v any, err error) { sealed, failed = v, err },
				}, c.key)
			}, c.at)
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				stop, err := Serve(ctx)
				if err != nil {
					return err
				}
				err = workflow.Sleep(ctx, 30*time.Second) // 봇의 활동
				stop()
				return errors.Join(err, workflow.Sleep(ctx, time.Hour))
			})
			if err := env.GetWorkflowError(); err != nil {
				t.Fatal(err)
			}
			if rejected != c.reject || c.reject && queue != "" {
				t.Errorf("받지 않음 %v, 발급 활동의 큐 %q", rejected, queue)
			}
			if c.kind != "" {
				wantError(t, failed, c.kind, false)
				return
			}
			if got, ok := sealed.([]byte); failed != nil || !ok || string(got) != "sealed" || queue != schedule.TaskQueue {
				t.Errorf("결과 %v, %v, 큐 %q", sealed, failed, queue)
			}
		})
	}
}
