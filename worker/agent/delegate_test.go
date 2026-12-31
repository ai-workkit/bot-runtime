package agent

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/task"
)

const answerSchema = `{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`

var question = handler.AgentJob{Prompt: "처리기가 만든 글\n", AnswerSchema: answerSchema}

// asHandler는 정의를 에이전트에 일을 맡기는 처리기로 바꾸는 치환이다.
var asHandler = []string{"kind: agent", "kind: handler\nentry: helper", "prompt: {file: prompt.md}\n", ""}

func (f *fixture) delegate(t *testing.T, r *Runner, job task.Task, q handler.AgentJob, prepare ...func(*testsuite.TestActivityEnvironment)) (handler.AgentAnswer, error) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	suite.SetLogger(f.log)
	env := suite.NewTestActivityEnvironment()
	env.SetTestTimeout(time.Minute)
	r.Register(env)
	for _, p := range prepare {
		p(env)
	}
	value, err := env.ExecuteActivity(DelegateName, job, q)
	if err != nil {
		return handler.AgentAnswer{}, err
	}
	var a handler.AgentAnswer
	if err := value.Get(&a); err != nil {
		t.Fatal(err)
	}
	return a, nil
}

// claudeSays는 value를 structured_output으로 낸 Claude Code의 결과다.
func claudeSays(value string) string {
	return strings.Replace(claudeAnswer, `"result":"답"`, `"result":"글","structured_output":`+value, 1)
}

func codexSays(text string) string {
	quoted, err := json.Marshal(text)
	check(err)
	return strings.Replace(codexAnswer, `"답"`, string(quoted), 1)
}

func TestDelegate(t *testing.T) {
	for _, c := range []struct{ cli, stdout, option, form string }{
		{"claude-code", claudeSays(`{"text":"답"}`), "--json-schema " + answerSchema, ""},
		{"codex", codexSays(`{"text":"답"}`), "--output-schema ", answerSchema},
	} {
		t.Run(c.cli, func(t *testing.T) {
			f := setup(t, scenario{CLI: "print", Stdout: c.stdout}, append([]string{"claude-code", c.cli}, asHandler...)...)
			r := f.runner(t)
			got, err := f.delegate(t, r, job(r), question)
			if err != nil {
				t.Fatal(err)
			}
			if string(got.Value) != `{"text":"답"}` || got.Job != question.Digest() {
				t.Errorf("답 %+v", got)
			}
			cli := f.seen(t)
			if args := strings.Join(cli.Args, " "); !strings.Contains(args, c.option) || cli.Form != c.form {
				t.Errorf("CLI 인자 %s\n파일로 넘긴 형식 %s", args, cli.Form)
			}
			if cli.Stdin != question.Prompt { // 이벤트 본문을 붙이지 않는다
				t.Errorf("표준 입력 %q", cli.Stdin)
			}
			// 예산은 agent.run처럼 실행 전체를 호출 하나로 예약하고 CLI가 알려 준 값으로 정산한다
			want := []budget.Call{{Provider: "example", Model: "example-model", MaxOutputTokens: 1000}}
			if !slices.Equal(f.meter.calls, want) || !slices.Equal(f.meter.runs, []string{"helper helper:slack:Ev1"}) ||
				len(f.meter.usages) != 1 || *f.meter.usages[0] != (budget.Usage{InputTokens: 100, OutputTokens: 50}) {
				t.Errorf("예약 %+v %v, 정산 %+v", f.meter.calls, f.meter.runs, f.meter.usages)
			}
			if span, attrs := f.attributes(t); span.Parent().SpanID().String() != "00f067aa0ba902b7" || attrs["bot.id"].AsString() != "helper" {
				t.Errorf("span의 부모 %s, 속성 %v", span.Parent().SpanID(), attrs)
			}
		})
	}
}

// 형식에 맞지 않는 답은 실패이고, 토큰을 썼으므로 정산하고 다시 시도하지 않는다. 답의 글은 오류에 남기지 않는다.
func TestDelegate_BadAnswer(t *testing.T) {
	long := `{"text":"` + strings.Repeat("a", handler.MaxAnswerBytes) + `"}`
	for _, c := range []struct{ name, cli, stdout, want string }{
		{"형식 위반", "claude-code", claudeSays(`{"비밀":"비밀 자료"}`), ErrTypeAnswer},
		{"structured_output이 없음", "claude-code", claudeAnswer, ErrTypeOutput},
		{"실패한 결과", "claude-code", strings.Replace(claudeSays(`{"text":"답"}`), `"is_error":false`, `"is_error":true`, 1), ErrTypeOutput},
		{"JSON이 아닌 글", "codex", codexSays("비밀 자료"), ErrTypeAnswer},
		{"겹친 키", "codex", codexSays(`{"text":"a","text":"비밀 자료"}`), ErrTypeAnswer},
		{"형식 위반", "codex", codexSays(`{"text":"답","더":"비밀 자료"}`), ErrTypeAnswer},
		{"너무 긴 답", "codex", codexSays(long), ErrTypeAnswer},
	} {
		t.Run(c.cli+" "+c.name, func(t *testing.T) {
			f := setup(t, scenario{CLI: "print", Stdout: c.stdout}, append([]string{"claude-code", c.cli}, asHandler...)...)
			r := f.runner(t)
			_, err := f.delegate(t, r, job(r), question)
			wantFailure(t, err, c.want, false)
			if strings.Contains(err.Error(), "비밀") {
				t.Errorf("오류에 답의 글이 있음: %v", err)
			}
			if len(f.meter.usages) != 1 || f.meter.usages[0] == nil || f.meter.usages[0].OutputTokens != 50 {
				t.Errorf("정산 %+v", f.meter.usages)
			}
		})
	}
}

// 쓸 수 없는 형식은 예산을 예약하기 전에 걸린다. 다른 문서를 가리키는 형식은 호스트의 파일을 읽을 수 있다.
func TestDelegate_BadSchema(t *testing.T) {
	file := filepath.Join(t.TempDir(), "schema.json")
	if err := os.WriteFile(file, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{`{"type":"없는 타입"}`, `{"$ref":"file://` + file + `"}`, ``} {
		f := setup(t, scenario{CLI: "ok"}, asHandler...)
		r := f.runner(t)
		_, err := f.delegate(t, r, job(r), handler.AgentJob{Prompt: "a", AnswerSchema: text})
		wantFailure(t, err, ErrTypeTask, false)
		if len(f.meter.calls) != 0 || f.seen(t) != nil {
			t.Errorf("%q: 예약 %v", text, f.meter.calls)
		}
	}
}

// 활동은 자기 kind의 정의만 받는다. 정의에 agent가 없는 처리기는 이 워커에 없는 정의다.
func TestDelegate_Kind(t *testing.T) {
	plain := append([]string{
		"agent: {cli: claude-code, sandbox_policy: strict}\n", "",
		"models: [{provider: example, name: example-model, reasoning_effort: high}]", "models: []",
		"max_tokens_per_run: 1000", "max_tokens_per_run: 0", "max_cost_per_day: 1", "max_cost_per_day: 0",
	}, asHandler...)
	f := setup(t, scenario{CLI: "ok"}, asHandler...)
	r := f.runner(t)
	handled := job(r)
	_, err := f.execute(t, r, handled)
	wantFailure(t, err, ErrTypeVersion, true)

	f = setup(t, scenario{CLI: "ok"})
	r = f.runner(t)
	_, err = f.delegate(t, r, job(r), question)
	wantFailure(t, err, ErrTypeVersion, true)

	f = setup(t, scenario{CLI: "ok"}, plain...)
	r = f.runner(t)
	_, err = f.delegate(t, r, handled, question)
	wantFailure(t, err, ErrTypeVersion, true)
	if len(r.bots) != 0 || f.seen(t) != nil || len(f.meter.calls) != 0 {
		t.Errorf("정의 %v, 예약 %v", r.bots, f.meter.calls)
	}
}

// 예산, 시간, 도구 확인, 취소가 agent.run과 같은 결과를 낸다.
func TestDelegate_SameLimits(t *testing.T) {
	both := func(t *testing.T, s scenario, check func(t *testing.T, f *fixture, call func(task.Task) error), replace ...string) {
		t.Helper()
		t.Run("run", func(t *testing.T) {
			f := setup(t, s, replace...)
			r := f.runner(t)
			check(t, f, func(j task.Task) error {
				j.BotVersion = r.bots["helper"].version
				_, err := f.execute(t, r, j)
				return err
			})
		})
		t.Run("delegate", func(t *testing.T) {
			f := setup(t, s, slices.Concat(replace, asHandler)...)
			r := f.runner(t)
			check(t, f, func(j task.Task) error {
				j.BotVersion = r.bots["helper"].version
				_, err := f.delegate(t, r, j, question)
				return err
			})
		})
	}
	base := func() task.Task { return job(&Runner{bots: map[string]bot{}}) }

	t.Run("하루 예산", func(t *testing.T) {
		both(t, scenario{CLI: "ok"}, func(t *testing.T, f *fixture, call func(task.Task) error) {
			f.meter.refuse = temporal.NewNonRetryableApplicationError("", budget.Exceeded, nil)
			wantFailure(t, call(base()), budget.Exceeded, false)
			if f.seen(t) != nil {
				t.Error("CLI가 실행됨")
			}
		})
	})
	t.Run("앞 시도가 토큰을 씀", func(t *testing.T) {
		both(t, scenario{CLI: "ok"}, func(t *testing.T, f *fixture, call func(task.Task) error) {
			f.meter.granted = 999
			wantFailure(t, call(base()), ErrTypeBudget, false)
			if f.seen(t) != nil {
				t.Error("CLI가 실행됨")
			}
		})
	})
	t.Run("토큰 상한", func(t *testing.T) {
		out := strings.Replace(claudeSays(`{"text":"답"}`), `"outputTokens":50`, `"outputTokens":901`, 1)
		both(t, scenario{CLI: "print", Stdout: out}, func(t *testing.T, _ *fixture, call func(task.Task) error) {
			wantFailure(t, call(base()), ErrTypeBudget, false)
		})
	})
	t.Run("시간 상한", func(t *testing.T) {
		both(t, scenario{CLI: "hang"}, func(t *testing.T, f *fixture, call func(task.Task) error) {
			j := base()
			j.Budget.TimeoutSeconds = 1
			wantFailure(t, call(j), ErrTypeTimeout, false)
			if len(f.meter.usages) != 1 || f.meter.usages[0] != nil { // 예약한 만큼 쓴 것으로 남는다
				t.Errorf("정산 %+v", f.meter.usages)
			}
		})
	})
	t.Run("지난 deadline", func(t *testing.T) {
		both(t, scenario{CLI: "ok"}, func(t *testing.T, f *fixture, call func(task.Task) error) {
			j := base()
			j.Deadline = time.Now().Add(-time.Second).UTC().Truncate(time.Second)
			wantFailure(t, call(j), ErrTypeTimeout, false)
			if len(f.meter.calls) != 0 {
				t.Error("예산을 예약함")
			}
		})
	})
	t.Run("도구 목록이 다름", func(t *testing.T) {
		both(t, scenario{CLI: "ok", Domains: []string{proxy(t, "read_issue", "read_file")}}, func(t *testing.T, f *fixture, call func(task.Task) error) {
			wantFailure(t, call(base()), ErrTypeTool, false)
			if f.seen(t) != nil {
				t.Error("CLI가 실행됨")
			}
		}, "tools: []", "tools: [read_issue]")
	})
	t.Run("런처의 거부", func(t *testing.T) {
		both(t, scenario{Launcher: "refuse"}, func(t *testing.T, f *fixture, call func(task.Task) error) {
			wantFailure(t, call(base()), ErrTypeRefused, false)
			if *f.meter.usages[0] != (budget.Usage{}) {
				t.Errorf("정산 %+v", f.meter.usages)
			}
		})
	})
}

func TestDelegate_WorkerStops(t *testing.T) {
	f := setup(t, scenario{CLI: "hang"}, asHandler...)
	r := f.runner(t)
	stop := make(chan struct{})
	go func() { // CLI가 뜬 뒤에 멈춘다
		defer close(stop)
		for t.Context().Err() == nil {
			if _, err := os.Stat(filepath.Join(f.out, "cli.pid")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	_, err := f.delegate(t, r, job(r), question, func(env *testsuite.TestActivityEnvironment) { env.SetWorkerStopChannel(stop) })
	wantFailure(t, err, ErrTypeStopping, true)
	f.wantDead(t, "cli", "child")
}
