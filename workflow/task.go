package workflow

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-record/record"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/querytoken"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/worker/agent"
	"github.com/ai-workkit/bot-runtime/worker/declarative"
)

// Run이 새로 만드는 ApplicationError의 종류. ErrTypeDefinition만 다시 시도한다.
const (
	ErrTypeMismatch    = "task_mismatch"    // 작업이 이 실행의 것이 아님. 기록하지 않는다
	ErrTypeDefinition  = "task_definition"  // 봇의 정의를 찾지 못함
	ErrTypeUnsupported = "task_unsupported" // 부를 활동이 없는 kind
	ErrTypeTimeout     = "task_timeout"     // 활동을 부르기 전에 deadline이 지남
	ErrTypeOutput      = "task_output"      // 출력이 이 작업의 것이 아님
	ErrTypeRefused     = "proposal_refused" // 거부된 제안이 있음
	ErrTypeNotApproved = "proposal_closed"  // 실행되지 않고 끝난 제안이 있음
)

const (
	botKindActivity = "workflow.bot_kind"
	// kind를 읽는 로컬 활동의 값이다. 이름 그대로가 아닌 것은 Temporal에서 돌지 않는 외부 워커뿐이다.
	kindExternalElsewhere = "external_elsewhere"
	externalActivity      = "external.run"
)

// 측정값이 아닌 설계 값이다.
const (
	// cleanup은 활동이 deadline에 스스로 멈추고 정리하는 시간이다.
	cleanup = 2 * time.Minute
	// definitionWait는 디스패처가 새 정의를 먼저 읽은 배포 중을 위한 값이다.
	definitionWait = 5 * time.Minute
)

// State는 Continue-As-New로 넘기는 값이다. 처음 실행에서는 비어 있다.
type State struct {
	Output *task.Output   `json:"output,omitempty"` // 봇의 활동이 끝났으면 있다
	Run    jsontext.Value `json:"run,omitzero"`     // 그 활동이 남긴 기록

	Proposals []proposal `json:"proposals,omitempty"` // 그 활동의 제안
}

// Run은 task.v1 워크플로다. 예약이 시작하면 given이 nil이다.
// 워커에는 Definitions, budget.Slots, budget.Daily를 함께 등록한다.
func Run(ctx workflow.Context, given *task.Task, state State) error {
	t, err := own(ctx, given, state)
	if err != nil {
		return err
	}
	return runrecord.Execute(ctx, t, func(ctx workflow.Context) (jsontext.Value, error) {
		var signals Signals
		if state.Output == nil {
			var err error
			if state, err = runBot(ctx, t); err != nil {
				return settle(ctx, t, state.Proposals, state.Run, err)
			}
		}
		err := signals.Continue(ctx, t, func() any { return state })
		if workflow.IsContinueAsNewError(err) {
			return state.Run, err
		}
		part := state.Run
		if err == nil {
			part, err = post(ctx, t, state)
		}
		return settle(ctx, t, state.Proposals, part, err)
	})
}

// own은 이 실행의 작업을 돌려준다. 워크플로 ID는 암호화하지 않은 값이고 task_id는 암호문 안에 있어,
// 둘을 비교하면 다른 실행의 암호문을 옮겨 넣은 입력이 걸린다.
func own(ctx workflow.Context, given *task.Task, state State) (task.Task, error) {
	info := workflow.GetInfo(ctx)
	var t task.Task
	if given != nil {
		t = *given
	} else {
		var err error
		if t, err = schedule.Task(ctx); err != nil {
			return task.Task{}, err
		}
	}
	continued := info.ContinuedExecutionRunID != ""
	var ok bool
	switch {
	case t.EventRef.Source != "schedule":
		ok = given != nil && info.WorkflowExecution.ID == t.TaskID
	// run_once로 따라잡은 실행은 ID의 시각과 received_at이 다를 수 있어 접두사까지만 본다.
	case strings.HasPrefix(info.WorkflowExecution.ID, t.BotID+":schedule:"+t.EventRef.Type+"-"):
		ok = given == nil || continued
	}
	// 처음 실행에 넘긴 state는 봇의 활동을 건너뛰고 게시하게 한다.
	if !ok || !continued && (state.Output != nil || len(state.Run) > 0 || len(state.Proposals) > 0) {
		return task.Task{}, temporal.NewNonRetryableApplicationError("이 실행의 작업이 아님", ErrTypeMismatch, nil)
	}
	return t, nil
}

// runBot은 봇의 활동을 부르고 제안을 낸다. 실패해도 돌려준 기록과 제안은 남긴다. 활동의 오류는 감싸지 않는다.
func runBot(ctx workflow.Context, t task.Task) (State, error) {
	kind, err := botKind(ctx, t)
	if err != nil {
		return State{}, err
	}
	if err := budget.Begin(ctx, t.BotID, t.TaskID, t.Deadline); err != nil {
		return State{}, err
	}
	if !t.Deadline.After(workflow.Now(ctx)) {
		return State{}, failure(ErrTypeTimeout, "활동을 부르기 전에 deadline이 지남")
	}
	stop, err := querytoken.Serve(ctx) // 봇의 활동이 도는 동안만 질의 토큰을 받게 한다
	if err != nil {
		return State{}, err
	}
	r, err := call(ctx, kind, t)
	stop()
	if err != nil {
		return State{Run: r.Run}, err
	}
	if err := task.CheckOutput(t, r.Output); err != nil { // 오류 문구에는 본문이 없다
		return State{Run: r.Run}, failure(ErrTypeOutput, "출력을 게시할 수 없음: %v", err)
	}
	made, err := submit(ctx, t, r.Proposals)
	return State{Output: &r.Output, Run: r.Run, Proposals: made}, err
}

// botKind는 정의의 kind를 이력에 남긴다. 워크플로 코드가 파일을 읽으면 재생할 때 달라질 수 있다.
func botKind(ctx workflow.Context, t task.Task) (string, error) {
	left := t.Deadline.Sub(workflow.Now(ctx))
	if left <= 0 {
		return "", failure(ErrTypeTimeout, "활동을 부르기 전에 deadline이 지남")
	}
	ctx = workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
		StartToCloseTimeout:    10 * time.Second,
		ScheduleToCloseTimeout: min(definitionWait, left),
		RetryPolicy:            &temporal.RetryPolicy{MaximumInterval: 30 * time.Second},
	})
	var kind string
	err := workflow.ExecuteLocalActivity(ctx, botKindActivity, t.BotID).Get(ctx, &kind)
	return kind, err
}

// call은 kind의 활동을 부른다. 제안은 처리기만 낸다.
func call(ctx workflow.Context, kind string, t task.Task) (handler.Result, error) {
	var r handler.Result
	// 활동 워커가 없는 큐에서 실행이 끝없이 기다리지 않게 하는 상한이다.
	bound := func(ctx workflow.Context, o workflow.ActivityOptions) workflow.Context {
		o.ScheduleToCloseTimeout = t.Deadline.Sub(workflow.Now(ctx)) + cleanup
		return workflow.WithActivityOptions(ctx, o)
	}
	var err error
	switch kind {
	case "handler":
		return callHandler(ctx, t, bound)
	case "declarative":
		var answer declarative.Result
		answer, err = declarative.Execute(ctx, t)
		r.Output, r.Run = answer.Output, answer.Run
	case "agent":
		var answer agent.Result
		err = workflow.ExecuteActivity(bound(ctx, agent.Options(t)), agent.ActivityName, t).Get(ctx, &answer)
		r.Output, r.Partial = answer.Output, answer.Partial
	case "external":
		r.Output, r.Run, err = callExternal(ctx, t, bound)
	default:
		err = failure(ErrTypeUnsupported, "부를 활동이 없는 kind: %s", kind)
	}
	if err != nil { // 실패한 활동의 기록은 오류의 details에 있다
		return handler.Result{}, err
	}
	return r, nil
}

// callHandler는 처리기를 부른다. 처리기가 에이전트에 일을 맡겼으면 kind: agent와 같은 옵션으로 에이전트를 부르고 답을 들려 다시 부른다.
func callHandler(ctx workflow.Context, t task.Task, bound func(workflow.Context, workflow.ActivityOptions) workflow.Context) (handler.Result, error) {
	var first handler.Result
	err := workflow.ExecuteActivity(bound(ctx, handler.Options(t)), handler.ActivityName, t).Get(ctx, &first)
	if err != nil {
		return handler.Result{}, err
	}
	if first.Job == nil {
		return first, nil
	}
	late := func() bool { return !t.Deadline.After(workflow.Now(ctx)) }
	kept := handler.Result{Partial: first.Partial} // 처리기를 다시 부르기 전에 실패한 실행의 기록
	if late() {
		return kept, failure(ErrTypeTimeout, "에이전트를 부르기 전에 deadline이 지남")
	}
	var answer handler.AgentAnswer
	if err := workflow.ExecuteActivity(bound(ctx, agent.Options(t)), agent.DelegateName, t, *first.Job).Get(ctx, &answer); err != nil {
		return kept, err
	}
	spent := answer.Partial
	answer.Partial = runrecord.Partial{}
	// merge는 두 기록을 잇는다. 합치지 못하면 앞 기록만 남기고 실행을 실패로 끝낸다
	merge := func(r handler.Result, a, b jsontext.Value) (handler.Result, error) {
		run, err := runrecord.Merge(a, b)
		if err != nil {
			return handler.Result{Partial: runrecord.Partial{Run: a}}, temporal.NewNonRetryableApplicationError("에이전트의 기록을 합치지 못함", runrecord.ErrType, err)
		}
		r.Run = run
		return r, nil
	}
	if late() {
		if kept, err = merge(kept, first.Run, spent.Run); err != nil {
			return kept, err
		}
		return kept, failure(ErrTypeTimeout, "에이전트의 답을 받은 뒤에 deadline이 지남")
	}
	// 처리기를 처음부터 다시 부르므로 first의 기록은 합치지 않는다. 합치면 단계가 두 번 남는다. 에이전트는 한 번만 돌았다
	var last handler.Result
	if err := workflow.ExecuteActivity(bound(ctx, handler.Options(t)), handler.ResumeName, t, answer).Get(ctx, &last); err != nil {
		return handler.Result{Partial: spent}, err
	}
	return merge(last, spent.Run, last.Run)
}

// callExternal은 전용 워커를 부른다. 옵션은 docs/design/tasks/rt-uiqa.md 「호출」.
func callExternal(ctx workflow.Context, t task.Task, bound func(workflow.Context, workflow.ActivityOptions) workflow.Context) (task.Output, jsontext.Value, error) {
	timeout := time.Duration(t.Budget.TimeoutSeconds) * time.Second
	var r struct {
		Output task.Output    `json:"output"`
		Run    jsontext.Value `json:"run"`
	}
	err := budget.WithSlot(ctx, t.BotID, t.Deadline.Add(-timeout), func(ctx workflow.Context, holder string) error {
		ctx = bound(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: timeout + time.Minute,
			HeartbeatTimeout:    budget.SlotHeartbeatTimeout,
			WaitForCancellation: true,
			RetryPolicy:         &temporal.RetryPolicy{MaximumInterval: 30 * time.Second, MaximumAttempts: 3},
		})
		return workflow.ExecuteActivity(ctx, externalActivity, holder, t).Get(ctx, &r)
	})
	if err != nil {
		return task.Output{}, nil, err
	}
	return r.Output, r.Run, nil
}

// post는 출력을 게시기에 넘기고 봇의 기록에 게시 결과를 더한다. 대상이나 본문이 없으면 부르지 않는다.
func post(ctx workflow.Context, t task.Task, state State) (jsontext.Value, error) {
	if t.ReplyTo == nil || strings.TrimSpace(state.Output.Body) == "" {
		return state.Run, nil
	}
	ctx = workflow.WithActivityOptions(ctx, publish.Options())
	var receipt publish.Receipt
	if err := workflow.ExecuteActivity(ctx, publish.OutputActivity, t, *state.Output).Get(ctx, &receipt); err != nil {
		return state.Run, err
	}
	var ref jsontext.Value
	if receipt.Ref != "" {
		ref = runrecord.Attrs(record.Span{runrecord.PublishedRef: receipt.Ref})
	}
	part, err := runrecord.Merge(state.Run, receipt.Run, ref)
	if err != nil { // 글은 올라갔다. 합치지 못한 기록으로 성공이라 적지 않는다
		return state.Run, temporal.NewNonRetryableApplicationError("게시했지만 기록을 합치지 못함", runrecord.ErrType, err)
	}
	return part, nil
}

func failure(kind, format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), kind, nil)
}

// Definitions는 정의의 상위 디렉터리에서 봇의 kind를 읽는다.
type Definitions struct{ Dir string }

// Register는 Run을 dispatch.WorkflowType으로, kind를 읽는 로컬 활동을 workflow.bot_kind로 등록한다.
func (d Definitions) Register(w worker.Registry) {
	w.RegisterWorkflowWithOptions(Run, workflow.RegisterOptions{Name: dispatch.WorkflowType})
	w.RegisterActivityWithOptions(d.botKind, activity.RegisterOptions{Name: botKindActivity})
}

// botKind는 부를 때마다 정의를 다시 읽는다. bot_version이 맞는지는 봇의 활동이 확인한다.
func (d Definitions) botKind(_ context.Context, botID string) (string, error) {
	defs, _, err := botdef.Lint(d.Dir)
	if err != nil {
		return "", err
	}
	at := slices.IndexFunc(defs, func(def *botdef.Definition) bool { return def.ID == botID })
	if at < 0 {
		return "", temporal.NewApplicationError("정의에 없는 봇: "+botID, ErrTypeDefinition)
	}
	if def := defs[at]; def.Kind == "external" && (def.External == nil || def.External.RunsOn != "temporal") {
		return kindExternalElsewhere, nil
	}
	return defs[at].Kind, nil
}

// Budget은 budget.OpenDaily에 넘길 함수다. 부를 때마다 정의를 다시 읽는다. 없는 봇이면 다시 시도하지 않는다.
func (d Definitions) Budget(botID string) (botdef.Budget, error) {
	defs, _, err := botdef.Lint(d.Dir)
	if err != nil {
		return botdef.Budget{}, err
	}
	at := slices.IndexFunc(defs, func(def *botdef.Definition) bool { return def.ID == botID })
	if at < 0 {
		return botdef.Budget{}, temporal.NewNonRetryableApplicationError("정의에 없는 봇: "+botID, ErrTypeDefinition, nil)
	}
	return defs[at].Budget, nil
}
