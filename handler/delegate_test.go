package handler_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/ai-workkit/bot-record/record"

	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

// withAgent는 예제 정의에 에이전트를 더하는 치환이다.
var withAgent = []string{
	"entry: pr-size", "entry: pr-size\nagent: {cli: codex, sandbox_policy: strict}",
	"models: []", "models: [{provider: example, name: example-model}]",
	"max_tokens_per_run: 0", "max_tokens_per_run: 1000",
	"max_cost_per_day: 0", "max_cost_per_day: 1",
}

var question = handler.AgentJob{Prompt: "질문 <a>\n", AnswerSchema: `{ "type": "object", "required": ["text"] }`}

// asking은 q를 맡기고 받은 답을 origins와 함께 본문으로 내는 처리기다.
func asking(q handler.AgentJob, origins ...string) handle {
	return func(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
		runrecord.Set(ctx, record.Span{"bot.example.files": 3})
		value, err := handler.Delegate(ctx, q)
		if err != nil {
			return task.Output{}, nil, fmt.Errorf("묻기: %w", err)
		}
		out, err := t.NewOutput(task.Result{Body: string(value), ReadOrigins: origins})
		return out, nil, err
	}
}

func resume(t *testing.T, r *handler.Runner, job task.Task, a handler.AgentAnswer) (handler.Result, error) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	r.Register(env)
	var out handler.Result
	value, err := env.ExecuteActivity(handler.ResumeName, job, a)
	if err == nil {
		err = value.Get(&out)
	}
	return out, err
}

func TestDelegate(t *testing.T) {
	dir := definitions(t, withAgent...)
	job := newTask(t, dir, time.Now().Add(time.Hour))
	r := newRunner(t, dir, asking(question, task.OriginAgentSandbox))

	first, _, err := run(t, r, job)
	if err != nil {
		t.Fatal(err)
	}
	if first.Job == nil || *first.Job != question || first.Output.Body != "" || !strings.Contains(string(first.Run), "bot.example.files") {
		t.Fatalf("첫 결과 %+v", first)
	}
	last, err := resume(t, r, job, handler.AgentAnswer{Job: first.Job.Digest(), Value: jsontext.Value(`{"text":"답"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if last.Job != nil || last.Output.Body != `{"text":"답"}` || !strings.Contains(string(last.Run), "bot.example.files") {
		t.Errorf("다시 부른 결과 %+v", last)
	}
}

func TestDelegate_NeedsAgentInDefinition(t *testing.T) {
	dir := definitions(t)
	job := newTask(t, dir, time.Now().Add(time.Hour))
	var got error
	r := newRunner(t, dir, func(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
		_, got = handler.Delegate(ctx, question)
		return answer(ctx, t) // 오류를 삼켜도 맡긴 일이 나가지 않는다
	})
	out, _, err := run(t, r, job)
	if err != nil || out.Job != nil || !errors.Is(got, handler.ErrNoAgent) {
		t.Errorf("결과 %+v, %v. Delegate의 오류 %v", out, err, got)
	}
	if _, err := handler.Delegate(t.Context(), question); !errors.Is(err, handler.ErrNoAgent) {
		t.Errorf("활동 밖에서 부른 오류 %v", err)
	}
}

func TestDelegate_RejectsJob(t *testing.T) {
	dir := definitions(t, withAgent...)
	job := newTask(t, dir, time.Now().Add(time.Hour))
	for name, q := range map[string]handler.AgentJob{
		"빈 글":         {AnswerSchema: `{}`},
		"긴 글":         {Prompt: strings.Repeat("a", 64<<10+1), AnswerSchema: `{}`},
		"UTF-8이 아닌 글": {Prompt: "\xff", AnswerSchema: `{}`},
		"빈 형식":        {Prompt: "a"},
		"JSON이 아닌 형식": {Prompt: "a", AnswerSchema: `{`},
		"긴 형식":        {Prompt: "a", AnswerSchema: `"` + strings.Repeat("a", 16<<10) + `"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := run(t, newRunner(t, dir, asking(q)), job)
			_ = checkFailure(t, err, handler.ErrTypeHandler, true)
		})
	}
}

// 맡긴 일과 답이 어긋난 처리기의 출력은 쓰지 않는다.
func TestDelegate_Misuse(t *testing.T) {
	dir := definitions(t, withAgent...)
	job := newTask(t, dir, time.Now().Add(time.Hour))
	other := handler.AgentJob{Prompt: "다른 질문", AnswerSchema: question.AnswerSchema}
	given := handler.AgentAnswer{Job: question.Digest(), Value: jsontext.Value(`{"text":"답"}`)}
	swallow := func(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
		_, _ = handler.Delegate(ctx, question)
		return answer(ctx, t)
	}
	twice := func(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
		_, _ = handler.Delegate(ctx, question)
		return asking(other)(ctx, t)
	}
	for _, c := range []struct {
		name   string
		h      handle
		resume bool
		want   string
	}{
		{"맡기고 답을 냄", swallow, false, handler.ErrTypeDelegate},
		{"둘을 맡김", twice, false, handler.ErrTypeDelegate},
		{"다시 불려 다른 일을 맡김", asking(other, task.OriginAgentSandbox), true, handler.ErrTypeDelegate},
		{"다시 불려 답을 읽지 않음", answer, true, handler.ErrTypeDelegate},
		{"답을 쓰고 출처를 적지 않음", asking(question), true, handler.ErrTypeOutput},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRunner(t, dir, c.h)
			var err error
			if c.resume {
				_, err = resume(t, r, job, given)
			} else {
				_, _, err = run(t, r, job)
			}
			_ = checkFailure(t, err, c.want, false)
		})
	}
	// 답을 읽기 전의 일시 오류는 다시 시도한다
	_, err := resume(t, newRunner(t, dir, func(context.Context, task.Task) (task.Output, []handler.ProposedAction, error) {
		return task.Output{}, nil, errors.New("일시 오류")
	}), job, given)
	if app := (*temporal.ApplicationError)(nil); !errors.As(err, &app) || app.Type() != handler.ErrTypeHandler || app.NonRetryable() {
		t.Errorf("오류 %v", err)
	}
}

// 답을 버린 것도 답을 받은 실행이라 출처를 적어야 한다. 버릴 답이 없으면 거짓이다.
func TestDiscard(t *testing.T) {
	dir := definitions(t, withAgent...)
	job := newTask(t, dir, time.Now().Add(time.Hour))
	given := handler.AgentAnswer{Job: question.Digest(), Value: jsontext.Value(`{"text":"답"}`)}
	discarding := func(origins ...string) (handle, *bool) {
		got := new(bool)
		return func(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
			*got = handler.Discard(ctx)
			out, err := t.NewOutput(task.Result{ReadOrigins: origins})
			return out, nil, err
		}, got
	}

	h, got := discarding(task.OriginAgentSandbox)
	if out, err := resume(t, newRunner(t, dir, h), job, given); err != nil || !*got || out.Output.Body != "" {
		t.Errorf("결과 %+v, 버림 %t, %v", out, *got, err)
	}
	h, _ = discarding()
	_, err := resume(t, newRunner(t, dir, h), job, given)
	_ = checkFailure(t, err, handler.ErrTypeOutput, false)
	h, got = discarding()
	if _, _, err := run(t, newRunner(t, dir, h), job); err != nil || *got {
		t.Errorf("답 없이 불렀을 때 버림 %t, %v", *got, err)
	}
	if handler.Discard(t.Context()) {
		t.Error("활동 밖에서 참")
	}
}
