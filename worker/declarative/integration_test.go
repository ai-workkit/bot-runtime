//go:build integration

package declarative

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/eval"
	"github.com/ai-workkit/bot-runtime/internal/testenv"
	"github.com/ai-workkit/bot-runtime/model"
	"github.com/ai-workkit/bot-runtime/task"
)

// runTask는 task.v1 워크플로처럼 실행을 센 뒤 활동을 부른다.
func runTask(ctx workflow.Context, t task.Task) (Result, error) {
	if err := budget.Begin(ctx, t.BotID, t.TaskID, t.Deadline); err != nil {
		return Result{}, err
	}
	return Execute(ctx, t)
}

// start는 실제 Postgres의 자리와 예산, Temporal로 작업 하나를 시작한다.
func start(t *testing.T, m model.Client, toolProxy, dir string) (client.Client, client.WorkflowRun, *budget.Slots) {
	t.Helper()
	return startOn(t, testenv.As(t, testenv.Postgres(t, "../../migrations"), "bot_worker"), m, toolProxy, dir)
}

func openDaily(t *testing.T, db string, limits func(id string) (botdef.Budget, error)) *budget.Daily {
	t.Helper()
	prices := filepath.Join(t.TempDir(), "budget.yaml")
	write(t, prices, `max_steps_per_run: 10
spike: {days: 7, multiplier: 5, min_tokens: 200000}
prices: [{provider: anthropic, name: claude-test, input: 1, cache_read: 0.1, cache_write: 2, output: 5}]
`)
	config, err := budget.ReadConfig(prices)
	if err != nil {
		t.Fatal(err)
	}
	daily, err := budget.OpenDaily(t.Context(), db, config, limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(daily.Close)
	return daily
}

func startOn(t *testing.T, db string, m model.Client, toolProxy, dir string) (client.Client, client.WorkflowRun, *budget.Slots) {
	t.Helper()
	slots, err := budget.OpenSlots(t.Context(), db, Limits(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(slots.Close)
	daily := openDaily(t, db, func(id string) (botdef.Budget, error) {
		defs, err := Definitions(dir, queue)
		if err != nil || len(defs) != 1 || defs[0].ID != id {
			return botdef.Budget{}, fmt.Errorf("봇 %s의 정의: %v", id, err)
		}
		return defs[0].Budget, nil
	})
	runner, err := New(Config{
		BotsDir: dir, Queue: queue, Models: map[string]model.Client{"anthropic": m}, ToolProxy: toolProxy, Slots: slots, Daily: daily,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := testenv.Temporal(t)
	w := worker.New(c, queue, worker.Options{})
	w.RegisterWorkflow(runTask)
	slots.Register(w)
	daily.Register(w)
	runner.Register(w)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	j := job(t, dir)
	run, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{ID: j.TaskID, TaskQueue: queue, WorkflowExecutionTimeout: 2 * time.Minute}, runTask, j)
	if err != nil {
		t.Fatal(err)
	}
	return c, run, slots
}

func TestExecute_EventToOutputAndReplay(t *testing.T) {
	dir := bots(t)
	address, called := proxy(t, "본문: 10시")
	// 첫 호출의 과부하는 토큰을 쓰지 않아 활동이 다시 시도된다
	m := &script{replies: []func() (model.Response, error){
		breaks(model.Usage{}, &model.Error{Status: 529, Kind: "overloaded_error", Retryable: true}), calls("read_issue"), says("10시입니다."),
	}}
	c, run, slots := start(t, m, address, dir)
	var got Result
	if err := run.Get(t.Context(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Output.Body != "10시입니다." || got.Usage.ToolCalls != 1 || len(m.requests) != 3 || len(*called) != 1 {
		t.Errorf("결과 %+v, 모델 호출 %d번, 도구 호출 %d번", got, len(m.requests), len(*called))
	}
	if usage, err := slots.Usage(t.Context()); err != nil || len(usage) != 0 {
		t.Errorf("반납하지 않은 자리 %+v, %v", usage, err)
	}

	var h history.History
	for events := c.GetWorkflowHistory(t.Context(), run.GetID(), run.GetRunID(), false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT); events.HasNext(); {
		e, err := events.Next()
		if err != nil {
			t.Fatal(err)
		}
		h.Events = append(h.Events, e)
	}
	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(runTask)
	if err := replayer.ReplayWorkflowHistory(nil, &h); err != nil {
		t.Errorf("재생: %v", err)
	}
	if len(m.requests) != 3 {
		t.Errorf("재생하며 모델을 다시 부름: 모두 %d번", len(m.requests))
	}
}

// 모델 요청의 비용이 하루 사용량에 쌓이고, 실행당 단계 상한에 닿으면 다음 요청을 보내지 않는다.
func TestExecute_CountsCostAndStopsAtLimit(t *testing.T) {
	dir := bots(t, "max_cost_per_day: 1}", "max_cost_per_day: 1, max_steps_per_run: 2}")
	owner := testenv.Postgres(t, "../../migrations")
	address, _ := proxy(t, "본문")
	m := &script{replies: []func() (model.Response, error){calls("read_issue")}}
	_, run, _ := startOn(t, testenv.As(t, owner, "bot_worker"), m, address, dir)
	err := run.Get(t.Context(), nil)
	var app *temporal.ApplicationError
	var reason budget.Reason
	if !errors.As(err, &app) || app.Type() != budget.Exceeded || app.Details(&reason) != nil || reason != budget.RunSteps {
		t.Fatalf("오류 %v, 이유 %q", err, reason)
	}
	if len(m.requests) != 2 {
		t.Errorf("모델 호출 %d번", len(m.requests))
	}
	conn, err := pgx.Connect(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(t.Context())) }()
	var runs, settled int
	var tokens, cost int64
	if err := conn.QueryRow(t.Context(), `
SELECT runs, tokens, cost_nano, (SELECT count(*) FROM budget_call WHERE settled AND run_id = $1)
  FROM budget_day WHERE bot_id = 'doc-bot'`, run.GetID()).Scan(&runs, &tokens, &cost, &settled); err != nil {
		t.Fatal(err)
	}
	// 요청 하나는 입력 100토큰 × 1 USD, 출력 10토큰 × 5 USD(100만 토큰당)
	if runs != 1 || settled != 2 || tokens != 220 || cost != 2*(100_000+50_000) {
		t.Errorf("실행 %d, 정산한 요청 %d, 토큰 %d, 비용 %dnUSD", runs, settled, tokens, cost)
	}
}

type broken struct{ calls atomic.Int32 }

func (b *broken) Generate(context.Context, model.Request) (model.Response, error) {
	b.calls.Add(1)
	panic("버그")
}

func TestExecute_PanicIsNotRetried(t *testing.T) {
	m := new(broken)
	_, run, _ := start(t, m, "", bots(t, "tools: [read_issue]", "tools: []"))
	if err := run.Get(t.Context(), nil); err == nil {
		t.Error("패닉한 실행이 성공함")
	}
	if n := m.calls.Load(); n != 1 {
		t.Errorf("모델을 %d번 부름", n)
	}
}

// 정의 검사의 경고가 말하는 값이 실제 예약의 경계다. 모델을 부르다 워커가 죽으면 예약이 남고, 다음 시도는 그만큼 뺀 상한으로 부른다.
func TestRun_AgainAfterDeadWorker(t *testing.T) {
	settings := eval.Settings{Provider: "anthropic", Model: "claude-test", Prompt: "질문에 답한다."}
	const event = "질문"
	input := estimate(len(system(settings, rules{nil, maxToolCalls})) + len(event))
	boundary := botdef.MaxReplyTokens + botdef.MinReplyTokens + 2*input
	limits := botdef.Budget{MaxRunsPerDay: 10, MaxCostPerDay: 10}
	daily := openDaily(t, testenv.As(t, testenv.Postgres(t, "../../migrations"), "bot_worker"),
		func(string) (botdef.Budget, error) { return limits, nil })
	for name, c := range map[string]struct {
		tokens int64
		again  bool
	}{"경계": {boundary, true}, "하나 모자람": {boundary - 1, false}} {
		limits.MaxTokensPerRun = c.tokens
		if err := daily.Start(t.Context(), "doc-bot", name); err != nil {
			t.Fatal(err)
		}
		attempt := func(m model.Client) error {
			run := func(ctx context.Context) error {
				_, err := (&conversation{
					client: m, settings: settings, maxTokens: c.tokens, event: event,
					cost: func(budget.Usage) *float64 { return nil },
					charge: func(ctx context.Context, call budget.Call, send func(context.Context, int64) (*budget.Usage, error)) error {
						return daily.Call(ctx, "doc-bot", name, call, send)
					},
				}).run(ctx)
				return err
			}
			env := new(testsuite.WorkflowTestSuite).NewTestActivityEnvironment()
			env.RegisterActivity(run)
			_, err := env.ExecuteActivity(run)
			return err
		}
		if err := attempt(new(broken)); err == nil { // 패닉은 정산을 건너뛴다
			t.Fatal("모델을 부르다 끝나지 않음")
		}
		answer := &script{replies: []func() (model.Response, error){says("답")}}
		if err := attempt(answer); (err == nil) != c.again || len(answer.requests) == 1 != c.again {
			t.Errorf("%s: 상한 %d에서 모델을 %d번 다시 부름, 오류 %v", name, c.tokens, len(answer.requests), err)
		}
	}
}
