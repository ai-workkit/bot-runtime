package workbot

import (
	"context"
	"errors"
	"fmt"

	"github.com/ai-workkit/work-bot/agent"
	"github.com/ai-workkit/work-bot/bot"
	"github.com/ai-workkit/work-bot/model"
	"github.com/ai-workkit/work-bot/route"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/registry"
	"github.com/ai-workkit/bot-runtime/task"
)

// Code는 코드 질문을 에이전트에 맡기는 설정이다. 필드는 모두 필수다.
type Code struct {
	// Definition은 agent가 있는 work-bot의 정의다. CLI, 정책, 모델, 도구, 시간은 여기서만 나온다.
	Definition *botdef.Definition
	// Internal은 runtime.yaml의 internal_providers다. 비어 있어도 된다.
	Internal []string
	// Classifier는 규칙에 맞지 않은 글이 코드 질문인지 고른다. work-bot의 규칙 파일에는 코드 질문을 적을 수 없다.
	// 답을 들고 다시 부른 때에도 불리므로 같은 글에 같은 분기를 내야 한다.
	Classifier bot.Classifier
}

// code는 검사를 마친 Code다.
type code struct {
	Code
	config  agent.Config
	classes *route.Classes
}

func newCode(c Code) (*code, error) {
	d := c.Definition
	if d == nil || d.Agent == nil || len(d.Models) != 1 || c.Classifier == nil {
		return nil, errors.New("workbot: 코드 질문에는 agent와 모델 하나가 있는 정의와 분류기가 필요함")
	}
	reg, err := registry.Load()
	if err != nil {
		return nil, err
	}
	out := &code{Code: c, config: agent.Config{
		CLI: d.Agent.CLI, SandboxPolicy: d.Agent.SandboxPolicy, Timeout: d.Budget.Timeout.Duration,
		Model: model.Ref{Provider: d.Models[0].Provider, Name: d.Models[0].Name},
	}}
	for _, name := range d.Tools {
		out.config.Tools = append(out.config.Tools, agent.Tool{Name: name, Readonly: reg.Tools[name].ReadOnly})
	}
	if out.classes, err = route.DefaultClasses(); err != nil {
		return nil, err
	}
	if _, err := agent.New(new(delegated), out.config); err != nil {
		return nil, fmt.Errorf("workbot: %w", err)
	}
	return out, nil
}

// connect는 b가 이 실행의 코드 질문을 run으로 맡기게 한다. 데이터 범위는 작업의 것으로 본다.
func (c *code) connect(b *bot.Bot, run *delegated, t task.Task) error {
	a, err := agent.New(run, c.config)
	if err != nil {
		return err
	}
	b.Agent, b.Classifier, b.Classes = a, c.Classifier, c.classes
	b.Models = model.Scope{DataScope: t.DataScope, Internal: c.Internal}
	return nil
}

// delegated는 실행 한 번의 agent.Runner다. 일을 handler.Delegate로 맡긴다.
type delegated struct {
	answered bool // 에이전트의 답을 읽음
}

// Run은 처음에는 handler.ErrDelegated를, 다시 불렸을 때는 에이전트의 답을 돌려준다.
// Objects는 비워 둔다. 도구 프록시가 에이전트에 돌려준 객체의 목록을 얻을 길이 없고, 답에 적힌 id는 에이전트가 지을 수 있다.
// 그래서 답의 문장은 모두 카드의 「못 한 것」으로 간다.
func (d *delegated) Run(ctx context.Context, job agent.Job) (agent.Result, error) {
	value, err := handler.Delegate(ctx, handler.AgentJob{Prompt: string(job.Prompt), AnswerSchema: string(job.AnswerSchema)})
	if err != nil {
		return agent.Result{}, err
	}
	d.answered = true
	return agent.Result{Answer: value}, nil
}
