package workbot

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/bot-record/record"
	"github.com/ai-workkit/work-bot/bot"
	"github.com/ai-workkit/work-bot/model"
	"github.com/ai-workkit/work-bot/route"
	"github.com/ai-workkit/work-bot/slackevent"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/schema"
	"github.com/ai-workkit/bot-runtime/task"
)

// fixed는 늘 같은 분기를 고르는 분류기다.
type fixed struct {
	route route.Handler
	calls int
}

func (*fixed) Model() model.Ref { return model.Ref{Provider: "example", Name: "example-small"} }

func (f *fixed) Classify(context.Context, string) (route.Guess, model.Call, error) {
	f.calls++
	return route.Guess{Handler: f.route, Confidence: 0.95}, model.Call{Step: "classify", Ref: f.Model()}, nil
}

// withAgent는 저장소의 정의에 에이전트를 더하는 치환이다.
var withAgent = []string{
	"enabled: false", "enabled: true",
	"entry: work-bot", "entry: work-bot\nagent: {cli: claude-code, sandbox_policy: code-read}",
	"models: []", "models: [{provider: example, name: example-model}]",
	"tools: []", "tools: [read_issue, read_pull_request]",
	"max_tokens_per_run: 0", "max_tokens_per_run: 1000",
	"max_cost_per_day: 0", "max_cost_per_day: 1",
}

// codeBot은 정의의 사본을 고쳐 켠 봇이다.
type codeBot struct {
	dir     string
	def     *botdef.Definition
	threads *thread
	class   *fixed
	runner  *handler.Runner
	job     task.Task
}

func newCodeBot(t *testing.T, text string, oldnew ...string) *codeBot {
	t.Helper()
	b := &codeBot{dir: t.TempDir(), threads: new(thread), class: &fixed{route: route.CodeAgent}}
	if err := os.CopyFS(filepath.Join(b.dir, "work-bot"), os.DirFS("../../bots/work-bot")); err != nil {
		t.Fatal(err)
	}
	runtime, err := os.ReadFile("../../bots/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(b.dir, "work-bot", "bot.yaml")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	def := string(data)
	for pair := range slices.Chunk(slices.Concat(withAgent, oldnew), 2) {
		if !strings.Contains(def, pair[0]) {
			t.Fatalf("정의에 %q가 없음", pair[0])
		}
		def = strings.Replace(def, pair[0], pair[1], 1)
	}
	for name, data := range map[string][]byte{file: []byte(def), filepath.Join(b.dir, "runtime.yaml"): runtime} {
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if b.def, err = botdef.Parse("bot.yaml", []byte(def)); err != nil {
		t.Fatal(err)
	}
	h, err := New(Config{
		Threads: b.threads, Queries: (&ontology{}).open(t), Team: "platform-team",
		Code: &Code{Definition: b.def, Classifier: b.class},
	})
	if err != nil {
		t.Fatal(err)
	}
	if b.runner, err = handler.New(b.dir, map[string]handler.Handler{"work-bot": h}); err != nil {
		t.Fatal(err)
	}
	version, err := botdef.Version(filepath.Join(b.dir, "work-bot"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := event.New(event.Received{
		Source: event.SourceSlack, App: "A0CHAT", Tenant: "T0", Type: "app_mention", DedupeKey: "Ev1", Body: question(text).Input.Body,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if b.job, err = task.FromEvent(task.Run{
		Bot: b.def, Version: version, Deadline: time.Now().Add(time.Hour),
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01",
	}, e, 1, "chat"); err != nil {
		t.Fatal(err)
	}
	return b
}

// call은 처리기 활동을 부른다. answer가 nil이 아니면 그 답을 들고 다시 부른다.
func (b *codeBot) call(t *testing.T, answer *handler.AgentAnswer) (handler.Result, record.Run, error) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	b.runner.Register(env)
	name, args := handler.ActivityName, []any{b.job}
	if answer != nil {
		name, args = handler.ResumeName, append(args, *answer)
	}
	value, err := env.ExecuteActivity(name, args...)
	if err != nil {
		return handler.Result{}, record.Run{}, err
	}
	var out handler.Result
	if err := value.Get(&out); err != nil {
		t.Fatal(err)
	}
	var rec record.Run
	if err := json.Unmarshal(out.Run, &rec); err != nil {
		t.Fatal(err)
	}
	return out, rec, nil
}

// reply는 에이전트 활동처럼 형식을 확인한 답을 만든다.
func reply(t *testing.T, j *handler.AgentJob, value string) *handler.AgentAnswer {
	t.Helper()
	if j == nil {
		t.Fatal("맡긴 일이 없음")
	}
	form, err := schema.Compile(j.AnswerSchema)
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(form, []byte(value)); err != nil {
		t.Fatal(err)
	}
	return &handler.AgentAnswer{Job: j.Digest(), Value: jsontext.Value(value)}
}

const codeQuestion = "재시도 횟수는 어디서 정해?"

// 에이전트가 근거라고 적은 id는 도구가 돌려줬는지 알 수 없어 근거로 쓰지 않는다. 문장은 「못 한 것」으로 간다.
func TestCode_Delegates(t *testing.T) {
	b := newCodeBot(t, codeQuestion)
	first, rec, err := b.call(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Job == nil || !strings.Contains(first.Job.Prompt, `{"question":"`+codeQuestion+`"}`) || first.Output.Body != "" {
		t.Fatalf("첫 결과 %+v", first)
	}
	if rec.Attrs["bot.work_bot.route"] != "code_agent" || rec.Attrs["bot.work_bot.card_kind"] != "none" || rec.Attrs[record.ExecutionStatus] != nil {
		t.Errorf("답을 기다리는 실행의 기록 %v", rec.Attrs)
	}

	last, rec, err := b.call(t, reply(t, first.Job,
		`{"claims":[{"evidence_ids":["pr:R_1#7"],"text":"client.go가 정함"}],"unverified":["운영 값"]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := "*확인한 것*\n없음\n*못 한 것*\n• 운영 값\n• client.go가 정함 (근거 없음)\n*근거*\n없음"
	if last.Job != nil || last.Output.Body != want {
		t.Errorf("답\n%s\n기대값\n%s", last.Output.Body, want)
	}
	if o := last.Output; len(o.EvidenceRefs) > 0 || o.EvidenceComplete || !slices.Equal(o.BodyOrigins, []string{task.OriginAgentSandbox, "slack_event"}) {
		t.Errorf("근거 %v, 다 모음 %t, 출처 %v", o.EvidenceRefs, o.EvidenceComplete, o.BodyOrigins)
	}
	if rec.Attrs["bot.work_bot.card_kind"] != "unconfirmed" || rec.Attrs[record.ExecutionStatus] != "success" {
		t.Errorf("기록 %v", rec.Attrs)
	}
}

// 형식에는 맞지만 카드로 만들 수 없는 답은 오류로 다시 시도하지 않고 확인하지 못했다고 답한다.
func TestCode_UnusableAnswer(t *testing.T) {
	for name, value := range map[string]string{
		"빈 답":     `{"claims":[],"unverified":[]}`,
		"글이 없는 답": `{"claims":[{"evidence_ids":[],"text":" "}],"unverified":[]}`,
		"서식 문자뿐":  `{"claims":[],"unverified":["\u200b"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			b := newCodeBot(t, codeQuestion)
			first, _, err := b.call(t, nil)
			if err != nil {
				t.Fatal(err)
			}
			last, rec, err := b.call(t, reply(t, first.Job, value))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(last.Output.Body, "코드 조회에 실패해") || rec.Attrs[record.ExecutionStatus] != bot.Undecidable ||
				!slices.Contains(last.Output.BodyOrigins, task.OriginAgentSandbox) {
				t.Errorf("답 %q, 출처 %v, 기록 %v", last.Output.Body, last.Output.BodyOrigins, rec.Attrs)
			}
		})
	}
}

// 에이전트가 도는 동안 사람이 답하면 맡긴 답을 버리고 아무것도 올리지 않는다.
func TestCode_HumanAnswersFirst(t *testing.T) {
	b := newCodeBot(t, codeQuestion)
	first, _, err := b.call(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	b.threads.messages = []slackevent.Message{{User: "U0OTHER", TS: "1798000001.000100"}}
	last, rec, err := b.call(t, reply(t, first.Job, `{"claims":[],"unverified":["모름"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if last.Output.Body != "" || !slices.Contains(last.Output.BodyOrigins, task.OriginAgentSandbox) || rec.Attrs[record.ExecutionStatus] != "success" {
		t.Errorf("답 %q, 출처 %v, 기록 %v", last.Output.Body, last.Output.BodyOrigins, rec.Attrs)
	}

	// 처음부터 사람이 답한 스레드에서는 맡기지 않는다
	out, _, err := b.call(t, nil)
	if err != nil || out.Job != nil || slices.Contains(out.Output.BodyOrigins, task.OriginAgentSandbox) {
		t.Errorf("결과 %+v, %v", out, err)
	}
}

// 다시 불렸을 때 분기가 바뀌면 에이전트의 답을 버렸는데 되물은 것처럼 끝내지 않는다.
func TestCode_RouteChanges(t *testing.T) {
	b := newCodeBot(t, codeQuestion)
	first, _, err := b.call(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	b.class.route = route.Clarify
	_, _, err = b.call(t, reply(t, first.Job, `{"claims":[],"unverified":["모름"]}`))
	if app := (*temporal.ApplicationError)(nil); !errors.As(err, &app) || app.Type() != handler.ErrTypeDelegate {
		t.Errorf("오류 %v", err)
	}
}

// 에이전트가 필요 없는 글과 고객 자료는 맡기지 않는다.
func TestCode_NotDelegated(t *testing.T) {
	for _, c := range []struct {
		name, text string
		route      route.Handler
		scope      string
		want       string
		classified int
	}{
		{"규칙에 맞는 글", "배포 문서 찾아줘", route.CodeAgent, "internal", "위키 조회가 연결되지 않아", 0},
		{"되물을 글", "안녕", route.Clarify, "internal", "무엇을 확인할까요?", 1},
		{"고객 자료", codeQuestion, route.CodeAgent, "customer", "무엇을 확인할까요?", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newCodeBot(t, c.text)
			b.class.route, b.job.DataScope = c.route, c.scope
			out, _, err := b.call(t, nil)
			if err != nil {
				t.Fatal(err)
			}
			if out.Job != nil || !strings.Contains(out.Output.Body, c.want) || b.class.calls != c.classified {
				t.Errorf("맡긴 일 %v, 답 %q, 분류 %d번", out.Job, out.Output.Body, b.class.calls)
			}
		})
	}
}

func TestNew_RejectsCode(t *testing.T) {
	good := newCodeBot(t, codeQuestion).def
	edit := func(change func(d *botdef.Definition)) *botdef.Definition {
		d := *good
		change(&d)
		return &d
	}
	for name, c := range map[string]Code{
		"정의 없음":      {Classifier: new(fixed)},
		"분류기 없음":     {Definition: good},
		"agent 없음":   {Definition: edit(func(d *botdef.Definition) { d.Agent = nil }), Classifier: new(fixed)},
		"모델 없음":      {Definition: edit(func(d *botdef.Definition) { d.Models = nil }), Classifier: new(fixed)},
		"도구 없음":      {Definition: edit(func(d *botdef.Definition) { d.Tools = nil }), Classifier: new(fixed)},
		"등록부에 없는 도구": {Definition: edit(func(d *botdef.Definition) { d.Tools = []string{"write_file"} }), Classifier: new(fixed)},
	} {
		if _, err := New(Config{Threads: thread{}, Queries: (&ontology{}).open(t), Team: "platform-team", Code: &c}); err == nil {
			t.Errorf("%s: 만들어짐", name)
		}
	}
}
