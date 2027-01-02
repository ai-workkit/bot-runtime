package declarative

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"

	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-runtime/model"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/wltoken"
	"github.com/ai-workkit/bot-runtime/worker/declarative/guardproxy"
)

// Queries는 온톨로지 저장된 질의를 부르는 프록시를 실행마다 띄우는 설정이다.
type Queries struct {
	Proxy *guardproxy.Launcher
	// Token은 이 실행의 query 토큰을 준다. querytoken.Ask가 만든다. 오류는 Temporal 이력에 남으므로 토큰을 넣지 않는다.
	Token func(ctx context.Context, t task.Task) (wltoken.Token, error)
}

// Open은 토큰을 받아 tools만 있는 프록시를 띄운다. 모델을 부르기 전이라 실패하면 다시 시도한다. 다시 물어도 같은 거부는 빼고다.
// 성공하면 stop을 반드시 부른다. 처리기도 이 함수로 연다.
func (q *Queries) Open(ctx context.Context, t task.Task, tools []string) (_ *guardproxy.Client, stop func() error, err error) {
	token, err := q.Token(ctx, t)
	if err != nil {
		app, ok := errors.AsType[*temporal.ApplicationError](err)
		return nil, nil, &failure{kind: ErrTypeTool, msg: fmt.Sprintf("온톨로지 질의의 토큰을 받지 못함: %v", err), retry: !ok || !app.NonRetryable()}
	}
	client, stop, err := q.Proxy.Start(ctx, tools, token.Compact())
	if err != nil {
		return nil, nil, &failure{kind: ErrTypeTool, msg: err.Error(), retry: true}
	}
	return client, stop, nil
}

// routed는 저장된 질의를 이 실행의 프록시로, 나머지 도구를 워커가 함께 쓰는 프록시로 보낸다.
type routed struct {
	queries     []string
	run, shared toolbox // shared는 queries 말고 다른 도구가 없으면 쓰지 않는다
}

func (r routed) Tools(ctx context.Context, names []string) ([]model.Tool, error) {
	rest := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(r.queries, name) })
	tools, err := r.run.Tools(ctx, r.queries)
	if err != nil || len(rest) == 0 {
		return tools, err
	}
	shared, err := r.shared.Tools(ctx, rest)
	return append(tools, shared...), err
}

func (r routed) Call(ctx context.Context, name string, args jsontext.Value) (string, bool, error) {
	if slices.Contains(r.queries, name) {
		return r.run.Call(ctx, name, args)
	}
	return r.shared.Call(ctx, name, args)
}
