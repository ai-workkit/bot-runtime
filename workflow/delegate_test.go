package workflow

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.opentelemetry.io/otel/trace/noop"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-record/record"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/worker/agent"
)

var question = handler.AgentJob{Prompt: "질문", AnswerSchema: `{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`}

// delegates는 처리기가 일을 맡기게 하고 에이전트와 다시 부른 처리기의 가짜를 등록한다.
func (h *harness) delegates(t *testing.T, ask func(ctx context.Context, j task.Task, q handler.AgentJob) (handler.AgentAnswer, error), again func(j task.Task, a handler.AgentAnswer) (handler.Result, error)) {
	t.Helper()
	note := func(ctx context.Context) {
		info := activity.GetInfo(ctx)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.calls = append(h.calls, invoked{info.ActivityType.Name, info.TaskQueue, info.ScheduleToCloseTimeout})
	}
	h.job = &question
	h.env.RegisterActivityWithOptions(func(ctx context.Context, j task.Task, q handler.AgentJob) (handler.AgentAnswer, error) {
		note(ctx)
		return ask(ctx, j, q)
	}, activity.RegisterOptions{Name: agent.DelegateName})
	h.env.RegisterActivityWithOptions(func(ctx context.Context, j task.Task, a handler.AgentAnswer) (handler.Result, error) {
		note(ctx)
		return again(j, a)
	}, activity.RegisterOptions{Name: handler.ResumeName})
}

func answered(_ context.Context, _ task.Task, q handler.AgentJob) (handler.AgentAnswer, error) {
	return handler.AgentAnswer{Job: q.Digest(), Value: jsontext.Value(`{"text":"답"}`)}, nil
}

func TestRun_DelegatesToAgent(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	starts := 0
	h.start = func() error { starts++; return nil }
	h.delegates(t, answered, func(j task.Task, a handler.AgentAnswer) (handler.Result, error) {
		if a.Job != question.Digest() {
			t.Errorf("답의 일 %s", a.Job)
		}
		return handler.Result{Output: output(t, j, string(a.Value)), Partial: part(record.Span{"bot.example.files": 4})}, nil
	})
	if err := h.run(&j, State{}); err != nil {
		t.Fatal(err)
	}
	if want := []string{handler.ActivityName, agent.DelegateName, handler.ResumeName, publish.OutputActivity}; !slices.Equal(h.names(), want) {
		t.Fatalf("부른 활동 %v", h.names())
	}
	for i, queue := range []string{"domain-platform-team", agent.TaskQueue, "domain-platform-team"} {
		if c := h.calls[i]; c.queue != queue || c.bound < 11*time.Minute || c.bound > 12*time.Minute {
			t.Errorf("%s의 큐 %q, ScheduleToCloseTimeout %v", c.name, c.queue, c.bound)
		}
	}
	// 실행은 한 번만 세고, 기록은 처음부터 다시 돈 처리기의 것이다
	if got := h.record(t); starts != 1 || h.posted[0].Body != `{"text":"답"}` || got["bot.example.files"] != int64(4) {
		t.Errorf("센 실행 %d, 게시 %+v, 기록 %v", starts, h.posted, got)
	}
}

// 에이전트가 실패하면 처리기를 다시 부르지 않고, 일을 맡기기 전의 기록과 에이전트의 오류 종류를 남긴다.
func TestRun_AgentFailsForHandler(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.delegates(t, func(context.Context, task.Task, handler.AgentJob) (handler.AgentAnswer, error) {
		return handler.AgentAnswer{}, temporal.NewNonRetryableApplicationError("", agent.ErrTypeAnswer, nil)
	}, nil)
	err := h.run(&j, State{})
	if errType(err) != agent.ErrTypeAnswer || !slices.Equal(h.names(), []string{handler.ActivityName, agent.DelegateName}) {
		t.Errorf("오류 %v, 활동 %v", err, h.names())
	}
	if got := h.record(t); got[runrecord.ErrorType] != agent.ErrTypeAnswer || got["bot.example.files"] != int64(3) {
		t.Errorf("기록 %v", got)
	}
}

// 다시 부른 처리기의 실패는 그 처리기가 남긴 기록만 갖는다.
func TestRun_ResumedHandlerFails(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.delegates(t, answered, func(task.Task, handler.AgentAnswer) (handler.Result, error) {
		return handler.Result{}, temporal.NewNonRetryableApplicationError("", handler.ErrTypeOutput, nil, part(record.Span{"bot.example.files": 4}))
	})
	if err := h.run(&j, State{}); errType(err) != handler.ErrTypeOutput {
		t.Errorf("오류 %v", err)
	}
	if got := h.record(t); got["bot.example.files"] != int64(4) || len(h.posted) != 0 {
		t.Errorf("기록 %v, 게시 %v", got, h.posted)
	}
}

func TestRun_DeadlineAroundAgent(t *testing.T) {
	t.Run("부르기 전", func(t *testing.T) {
		j := job("deploy-verify")
		h := newHarness(t, j)
		h.delegates(t, answered, nil)
		h.env.OnActivity(handler.ActivityName, mock.Anything, mock.Anything).After(11*time.Minute).Return(handler.Result{Job: &question}, nil)
		if err := h.run(&j, State{}); errType(err) != ErrTypeTimeout || len(h.calls) != 0 {
			t.Errorf("오류 %v, 활동 %v", err, h.names())
		}
	})
	t.Run("답을 받은 뒤", func(t *testing.T) {
		j := job("deploy-verify")
		h := newHarness(t, j)
		h.delegates(t, answered, nil)
		h.env.OnActivity(agent.DelegateName, mock.Anything, mock.Anything, mock.Anything).After(11*time.Minute).Return(handler.AgentAnswer{Value: jsontext.Value("{}")}, nil)
		if err := h.run(&j, State{}); errType(err) != ErrTypeTimeout || !slices.Equal(h.names(), []string{handler.ActivityName}) {
			t.Errorf("오류 %v, 활동 %v", err, h.names())
		}
	})
}

type asker struct{ asks int }

func (a *asker) Handle(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
	a.asks++
	value, err := handler.Delegate(ctx, question)
	if err != nil {
		return task.Output{}, nil, err
	}
	out, err := t.NewOutput(task.Result{Body: string(value), ReadOrigins: []string{task.OriginAgentSandbox}})
	return out, nil, err
}

type freeDaily struct{ calls int }

func (d *freeDaily) Call(ctx context.Context, _, _ string, c budget.Call, send func(context.Context, int64) (*budget.Usage, error)) error {
	d.calls++
	_, err := send(ctx, c.MaxOutputTokens)
	return err
}

// asking은 실제 처리기 활동과 에이전트 활동이다. 런처와 CLI만 가짜다.
type asking struct {
	bots     string
	job      task.Task
	handler  *asker
	daily    *freeDaily
	handlers *handler.Runner
	agents   *agent.Runner
}

// newAsking의 script는 런처 대신 도는 셸 스크립트다.
func newAsking(t *testing.T, script string) *asking {
	t.Helper()
	root := t.TempDir()
	tail := strings.NewReplacer("models: []", "models: [{provider: example, name: example-model}]\nagent: {cli: claude-code, sandbox_policy: strict}",
		"max_tokens_per_run: 0", "max_tokens_per_run: 1000", "max_cost_per_day: 0", "max_cost_per_day: 1").Replace(definitionTail)
	for file, text := range map[string]string{
		"bots/runtime.yaml":           "max_total_concurrency: 10\ninternal_providers: []\n",
		"bots/deploy-verify/bot.yaml": "id: deploy-verify\nenabled: true\nkind: handler\nentry: asker\n" + tail,
		"policies/strict.toml":        "version = 1\n",
		"work/.keep":                  "",
		"bot-guard":                   "#!/bin/sh\ncat >/dev/null\n" + script + "\n",
	} {
		file = filepath.Join(root, file)
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, []byte(text), 0o700)); err != nil {
			t.Fatal(err)
		}
	}
	a := &asking{bots: filepath.Join(root, "bots"), job: job("deploy-verify"), handler: new(asker), daily: new(freeDaily)}
	var err error
	if a.handlers, err = handler.New(a.bots, map[string]handler.Handler{"asker": a.handler}); err != nil {
		t.Fatal(err)
	}
	if a.agents, err = agent.New(agent.Config{
		BotsDir: a.bots, Launcher: filepath.Join(root, "bot-guard"), PolicyDir: filepath.Join(root, "policies"),
		WorkDir: filepath.Join(root, "work"), Tracer: noop.NewTracerProvider().Tracer(""), Daily: a.daily,
	}); err != nil {
		t.Fatal(err)
	}
	if a.job.BotVersion, err = botdef.Version(filepath.Join(a.bots, "deploy-verify")); err != nil {
		t.Fatal(err)
	}
	a.job.Budget.MaxTokens = 1000
	return a
}

// says는 structured_output이 answer인 CLI의 결과를 내는 스크립트다.
func says(answer string) string {
	return `echo '{"type":"result","is_error":false,"result":"","structured_output":` + answer + `}'`
}

func TestRun_HandlerAsksAgentCLI(t *testing.T) {
	for _, c := range []struct {
		name, answer, want string
		posted, asks       int
	}{
		{"형식에 맞는 답", `{"text":"답"}`, "", 1, 2},
		{"형식에 어긋난 답", `{"다른":"답"}`, agent.ErrTypeAnswer, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newAsking(t, says(c.answer))
			h := newHarness(t, a.job)
			h.real = a.handlers
			h.env.RegisterActivityWithOptions(a.agents.Delegate, activity.RegisterOptions{Name: agent.DelegateName})
			h.env.RegisterActivityWithOptions(a.handlers.Resume, activity.RegisterOptions{Name: handler.ResumeName})
			if err := h.run(&a.job, State{}); errType(err) != c.want {
				t.Fatalf("오류 %v, 기대값 %q", err, c.want)
			}
			if a.daily.calls != 1 || a.handler.asks != c.asks || len(h.posted) != c.posted {
				t.Fatalf("예약 %d번, 처리기 호출 %d번, 게시 %+v", a.daily.calls, a.handler.asks, h.posted)
			}
			if c.posted > 0 && (h.posted[0].Body != c.answer || !slices.Contains(h.posted[0].BodyOrigins, task.OriginAgentSandbox)) {
				t.Errorf("게시 %+v", h.posted[0])
			}
		})
	}
}
