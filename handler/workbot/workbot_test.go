package workbot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/bot-record/record"
	"github.com/ai-workkit/work-bot/slackevent"

	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/worker/declarative"
	"github.com/ai-workkit/bot-runtime/worker/declarative/guardproxy"
)

const openIssue = `{"type":"Issue","id":"issue:I_5","observed_at":"2026-12-31T03:00:00Z","stale":false,"properties":{
"key":"example-org/example-repo#5","title":"A&B <느림> 고치기","status":"open","assignee":"person:p1","labels":["bug","api"],
"url":"https://github.com/example-org/example-repo/issues/5"}}`

func answer(objects ...string) string {
	return `{"objects":[` + strings.Join(objects, ",") + `],"next":""}`
}

type thread struct {
	messages []slackevent.Message
	err      error
}

func (t thread) RepliesAfter(context.Context, string, string, string) ([]slackevent.Message, error) {
	return t.messages, t.err
}

// ontology는 board-issues의 응답을 돌려주는 가짜 bot-guard 프록시다. body가 비면 상류의 503을 알린다.
type ontology struct {
	body           string
	calls          []string
	opened, closed int
	openErr        error
}

func (o *ontology) open(t *testing.T) func(context.Context, task.Task) (Toolbox, func() error, error) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, _ := io.ReadAll(r.Body)
		o.calls = append(o.calls, r.URL.Path+" "+string(request))
		if o.body == "" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"ok":false,"error":{"code":"upstream_status","status":503}}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "body": o.body})
	}))
	t.Cleanup(server.Close)
	client, err := guardproxy.New(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return func(_ context.Context, got task.Task) (Toolbox, func() error, error) {
		if got.OnBehalfOf != "slack:T0/U0HUMAN" {
			t.Errorf("토큰을 받을 작업의 요청자 %q", got.OnBehalfOf)
		}
		if o.openErr != nil {
			return nil, nil, o.openErr
		}
		o.opened++
		return client, func() error { o.closed++; return nil }, nil
	}
}

func question(text string) task.Task {
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "event_id": "Ev1", "event": map[string]string{
		"type": "app_mention", "channel": "C0ROOM", "user": "U0HUMAN", "text": text, "ts": "1798000000.000100"}})
	return task.Task{
		TaskID: "work-bot:slack:Ev1", BotID: "work-bot", BotVersion: "0123456789abcdef", OnBehalfOf: "slack:T0/U0HUMAN",
		Input:   &task.Input{BodyRole: "data", BodyOrigin: "slack_event", Body: body},
		ReplyTo: &task.Target{Kind: "slack", App: "chat", Channel: "C0ROOM", ThreadTS: "1798000000.000100"},
	}
}

// run은 처리기를 한 번 부르고 출력과 남긴 속성을 돌려준다.
func run(t *testing.T, threads thread, o *ontology, job task.Task) (task.Output, record.Run, error) {
	t.Helper()
	h, err := New(Config{Threads: threads, Queries: o.open(t), Team: "platform-team"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, notes := runrecord.Begin(t.Context())
	out, proposals, err := h.Handle(ctx, job)
	if proposals != nil {
		t.Errorf("제안 %v", proposals)
	}
	if o.opened != o.closed {
		t.Errorf("연 프록시 %d개, 닫은 프록시 %d개", o.opened, o.closed)
	}
	part, partErr := notes.Partial()
	if partErr != nil {
		t.Fatal(partErr)
	}
	var got record.Run
	if err := json.Unmarshal(part.Run, &got); err != nil {
		t.Fatal(err)
	}
	return out, got, err
}

func TestHandle_AnswersIssue(t *testing.T) {
	o := &ontology{body: answer(strings.ReplaceAll(openIssue, "#5", "#55"), openIssue)}
	out, rec, err := run(t, thread{}, o, question("<@U0BOT> Example-Org/example-repo#5 어떻게 됐어?"))
	if err != nil {
		t.Fatal(err)
	}
	want := `*확인한 것*
• 「A&B <느림> 고치기」의 상태는 open. 2026-12-31 03:00 UTC에 수집 [1]
• 라벨: bug, api [1]
• 담당자가 있음 [1]
*못 한 것*
없음
*근거*
[1] <https://github.com/example-org/example-repo/issues/5|example-org/example-repo#5>`
	if out.Body != want {
		t.Errorf("답\n%s\n기대값\n%s", out.Body, want)
	}
	if !slices.Equal(out.EvidenceRefs, []string{"issue:I_5"}) || !slices.Equal(out.BodyOrigins, []string{"slack_event", "tool:board_issues"}) || out.EvidenceComplete {
		t.Errorf("근거 %v, 출처 %v, 근거를 다 모음 %v", out.EvidenceRefs, out.BodyOrigins, out.EvidenceComplete)
	}
	if want := []string{`/v1/call {"tool":"board_issues","args":{"team":"platform-team"}}`}; !slices.Equal(o.calls, want) {
		t.Errorf("프록시가 받은 요청 %q, 기대값 %q", o.calls, want)
	}
	for key, want := range map[string]any{
		"bot.rule_id": "issue-ref", "bot.work_bot.card_kind": "answer", "bot.work_bot.route": "issue_lookup",
		"bot.execution_status": "success", "bot.verified": 3.0, "bot.unverified": 0.0,
	} {
		if rec.Attrs[key] != want {
			t.Errorf("%s = %v, 기대값 %v", key, rec.Attrs[key], want)
		}
	}
	if len(rec.Steps) != 1 || rec.Steps[0].Attrs[record.ToolResultStatus] != "ok" {
		t.Errorf("도구 단계 %+v", rec.Steps)
	}
}

func TestHandle_IssueCards(t *testing.T) {
	const text = "example-org/example-repo#5"
	for _, c := range []struct {
		name, body   string
		want         string // 못 한 것에 있어야 하는 글
		status, kind string
		evidence     int
	}{
		{"목록에 없음", answer(), "닫혔거나", "success", "unconfirmed", 0},
		{"담당자를 모름", answer(strings.Replace(openIssue, "person:p1", "", 1)), "담당자. 없거나", "success", "answer", 1},
		{"오래된 값", answer(strings.Replace(openIssue, `"stale":false`, `"stale":true`, 1)), "출처와 맞춘 지 오래된 값", "success", "answer", 1},
		{"온톨로지 오류", "", "조회에 실패해", "undecidable", "unconfirmed", 0},
		{"잘린 응답", answer(openIssue)[:200], "조회에 실패해", "undecidable", "unconfirmed", 0},
		{"objects가 없는 응답", `{"next":""}`, "조회에 실패해", "undecidable", "unconfirmed", 0},
		{"뒤가 더 있는 응답", strings.Replace(answer(openIssue), `"next":""`, `"next":"p2"`, 1), "조회에 실패해", "undecidable", "unconfirmed", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, rec, err := run(t, thread{}, &ontology{body: c.body}, question(text))
			if err != nil {
				t.Fatal(err)
			}
			_, undone, _ := strings.Cut(out.Body, "*못 한 것*")
			if !strings.Contains(undone, c.want) || len(out.EvidenceRefs) != c.evidence {
				t.Errorf("답 %q, 근거 %v", out.Body, out.EvidenceRefs)
			}
			if rec.Attrs[record.ExecutionStatus] != c.status || rec.Attrs["bot.work_bot.card_kind"] != c.kind {
				t.Errorf("기록 %v", rec.Attrs)
			}
			if !slices.Contains(out.BodyOrigins, "tool:board_issues") {
				t.Errorf("도구를 부른 답의 출처 %v", out.BodyOrigins)
			}
		})
	}
}

func TestHandle_WithoutQuery(t *testing.T) {
	human := slackevent.Message{User: "U0OTHER", TS: "1798000001.000100"}
	for _, c := range []struct {
		name, text string
		threads    thread
		want       string
		kind       string
	}{
		{"되묻기", "안녕", thread{}, "무엇을 확인할까요?", "clarify"},
		{"위키는 아직 연결하지 않음", "배포 문서 찾아줘", thread{}, "위키 조회가 연결되지 않아", "unconfirmed"},
		{"사람이 이미 답함", "example-org/example-repo#5", thread{messages: []slackevent.Message{human}}, "", "none"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := &ontology{}
			out, rec, err := run(t, c.threads, o, question(c.text))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.Body, c.want) || (c.want == "") != (out.Body == "") || rec.Attrs["bot.work_bot.card_kind"] != c.kind {
				t.Errorf("답 %q, 기록 %v", out.Body, rec.Attrs)
			}
			if o.opened != 0 || !slices.Equal(out.BodyOrigins, []string{"slack_event"}) {
				t.Errorf("온톨로지를 %d번 엶, 출처 %v", o.opened, out.BodyOrigins)
			}
		})
	}
}

func TestHandle_Failures(t *testing.T) {
	scheduled, malformed := question(""), question("")
	scheduled.Input = nil
	malformed.Input.Body = []byte(`{"type":"event_callback","event":{"type":"message"}}`)
	for name, c := range map[string]struct {
		threads thread
		job     task.Task
	}{
		"이벤트 없음":     {thread{}, scheduled},
		"멘션이 아님":     {thread{}, malformed},
		"스레드를 읽지 못함": {thread{err: errors.New("읽지 못함")}, question("example-org/example-repo#5")},
	} {
		t.Run(name, func(t *testing.T) {
			if out, _, err := run(t, c.threads, &ontology{}, c.job); err == nil {
				t.Errorf("오류 없이 %q를 냄", out.Body)
			}
		})
	}

	out, rec, err := run(t, thread{}, &ontology{openErr: errors.New("토큰 없음")}, question("example-org/example-repo#5"))
	if err != nil || !strings.Contains(out.Body, "조회에 실패해") || strings.Contains(out.Body, "토큰") || rec.Attrs[record.ExecutionStatus] != "undecidable" {
		t.Errorf("질의를 열지 못한 답 %q, 기록 %v, %v", out.Body, rec.Attrs, err)
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	h, err := New(Config{Threads: thread{}, Queries: (&ontology{}).open(t), Team: "platform-team"})
	if err != nil {
		t.Fatal(err)
	}
	if out, _, err := h.Handle(ctx, question("안녕")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("기한이 지난 실행이 %q를 냄: %v", out.Body, err)
	}
}

func TestNew_RequiresConfig(t *testing.T) {
	queries := (&ontology{}).open(t)
	for name, c := range map[string]Config{
		"스레드": {Queries: queries, Team: "platform-team"},
		"질의":  {Threads: thread{}, Team: "platform-team"},
		"팀":   {Threads: thread{}, Queries: queries, Team: "a&team=b"},
	} {
		if _, err := New(c); err == nil {
			t.Errorf("%s 없이 만들어짐", name)
		}
	}
}

// 선언형 봇과 같은 함수로 프록시를 열고, 이슈 조회에 쓰는 질의만 부탁한다.
func TestStoredQueries(t *testing.T) {
	want := errors.New("토큰을 받지 못함")
	_, _, err := StoredQueries(func(_ context.Context, got task.Task, tools []string) (*guardproxy.Client, func() error, error) {
		if got.BotID != "work-bot" || !slices.Equal(tools, []string{"board_issues"}) {
			t.Errorf("작업 %q, 도구 %q", got.BotID, tools)
		}
		return nil, nil, want
	})(t.Context(), question("질문"))
	if !errors.Is(err, want) {
		t.Errorf("오류 %v", err)
	}
	_ = Config{Queries: StoredQueries(new(declarative.Queries).Open)}
}
