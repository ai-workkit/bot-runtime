// Package handler는 kind: handler 정의를 Go 처리기로 실행하는 Temporal 활동이다.
// 계약은 docs/design/tasks/rt-handler.md.
package handler

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"runtime/debug"
	"slices"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

// Handler는 봇 하나의 규칙 코드다. 게시·변경 토큰은 받지 않는다. 글은 출력으로, 변경은 제안으로만 낸다.
//
// 출력은 t.NewOutput으로 만들고, 실행 중에 읽은 도구의 결과는 Result.ReadOrigins에 task.ToolOrigin으로 적는다.
// 실행 기록에 더할 봇 고유 속성은 runrecord.Set(ctx, ...)으로 남긴다.
// 에이전트에 일을 맡기려면 Delegate를 부른다.
// ctx가 끝나면 돌아와야 한다. 워커가 죽으면 같은 작업으로 다시 불릴 수 있다.
type Handler interface {
	Handle(ctx context.Context, t task.Task) (task.Output, []ProposedAction, error)
}

// ProposedAction은 처리기가 내는 변경 제안이다. 승인을 거쳐 다른 프로세스가 실행한다.
type ProposedAction struct {
	Action       string         `json:"action"` // 액션 유형 id. 정의의 actions에 있는 값
	Params       map[string]any `json:"params"`
	Reason       string         `json:"reason"`
	EvidenceRefs []string       `json:"evidence_refs"`
	Attachments  []Attachment   `json:"attachments,omitempty"`
}

// Attachment는 제안에 딸린 파일이다. 타입이 attachment인 파라미터가 Name으로 가리킨다.
type Attachment struct {
	Name    string `json:"name"`
	Content []byte `json:"content"`
}

// Result는 활동의 결과다. 제안은 아직 정의의 actions와 대조하지 않은 값이다.
type Result struct {
	Output            task.Output      `json:"output,omitzero"`
	Proposals         []ProposedAction `json:"proposals,omitempty"`
	Job               *AgentJob        `json:"job,omitempty"` // 있으면 출력이 없다. 답을 받아 ResumeName으로 다시 부른다
	runrecord.Partial                  // 처리기가 남긴 기록. 실패하면 오류 details에 들어간다
}

// 워크플로가 부르는 활동 이름. ResumeName은 에이전트의 답을 들고 처리기를 처음부터 다시 부른다.
const (
	ActivityName = "handler.run"
	ResumeName   = "handler.resume"
)

// 활동이 돌려주는 ApplicationError의 종류. ErrTypeVersion과 ErrTypeHandler만 다시 시도한다.
const (
	ErrTypeVersion = "handler_version" // 이 워커가 읽은 정의에 없는 봇이나 버전
	ErrTypeTask    = "handler_task"    // 이 활동이 읽을 수 없는 작업
	ErrTypeTimeout = "handler_timeout" // 정의의 timeout이나 작업의 deadline을 넘김
	ErrTypePanic   = "handler_panic"
	ErrTypeHandler = "handler_error"  // 처리기가 돌려준 오류
	ErrTypeOutput  = "handler_output" // 출력이 작업이나 output.v1에 맞지 않음
	// ErrTypeDelegate는 일을 맡기고 ErrDelegated로 끝나지 않았거나 다시 불렸을 때 같은 일을 맡기지 않은 처리기의 실패다.
	ErrTypeDelegate = "handler_delegate"
)

// 측정값이 아닌 설계 값이다.
const (
	heartbeatTimeout = 30 * time.Second
	// versionRetry는 배포 중에 정의 버전이 다른 워커가 받은 작업을 다시 시도할 때까지의 시간이다.
	versionRetry = 2 * time.Minute
)

type bot struct {
	version string
	handler Handler
	agent   bool // 정의에 agent가 있어 일을 맡길 수 있다
}

// Runner는 처리기 활동이다.
type Runner struct {
	Bodies task.Bodies // 128KiB를 넘는 본문을 읽는 곳. nil이면 그런 작업은 실패한다

	bots map[string]bot
}

// New는 botsDir의 켜진 kind: handler 정의를 entry가 가리키는 처리기와 잇는다. handlers의 키가 entry다.
// 등록되지 않은 entry가 하나라도 있으면 오류라서 워커가 작업을 받지 않는다.
func New(botsDir string, handlers map[string]Handler) (*Runner, error) {
	defs, invalid, err := botdef.Lint(botsDir)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, e := range invalid {
		errs = append(errs, e)
	}
	bots := map[string]bot{}
	for _, def := range defs {
		if def.Kind != "handler" || !def.Enabled {
			continue
		}
		h, ok := handlers[def.Entry]
		if !ok {
			errs = append(errs, fmt.Errorf("handler: 정의 %s의 entry %s가 등록되지 않은 처리기임", def.ID, def.Entry))
			continue
		}
		version, err := botdef.Version(filepath.Join(botsDir, def.ID))
		if err != nil {
			return nil, err
		}
		bots[def.ID] = bot{version, h, def.Agent != nil}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &Runner{bots: bots}, nil
}

// Register는 활동을 워커에 등록한다.
func (r *Runner) Register(w worker.ActivityRegistry) {
	w.RegisterActivityWithOptions(r.Run, activity.RegisterOptions{Name: ActivityName})
	w.RegisterActivityWithOptions(r.Resume, activity.RegisterOptions{Name: ResumeName})
}

// Options는 워크플로가 이 활동을 부를 때 쓰는 설정이다. 큐는 정하지 않아 워크플로의 큐를 그대로 쓴다.
func Options(t task.Task) workflow.ActivityOptions {
	return workflow.ActivityOptions{
		// 시간 상한은 활동이 지킨다. 서버의 상한은 처리기가 ctx를 무시한 경우의 대비다.
		StartToCloseTimeout: time.Duration(t.Budget.TimeoutSeconds)*time.Second + time.Minute,
		HeartbeatTimeout:    heartbeatTimeout,
		WaitForCancellation: true,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
	}
}

// Run은 작업 하나를 처리기로 실행한다. 처리기가 에이전트에 일을 맡겼으면 Result.Job만 돌려준다.
func (r *Runner) Run(ctx context.Context, t task.Task) (Result, error) { return r.run(ctx, t, nil) }

// Resume은 에이전트의 답을 들고 처리기를 처음부터 다시 부른다.
func (r *Runner) Resume(ctx context.Context, t task.Task, a AgentAnswer) (Result, error) {
	return r.run(ctx, t, &a)
}

func (r *Runner) run(ctx context.Context, t task.Task, answer *AgentAnswer) (Result, error) {
	b, ok := r.bots[t.BotID]
	if !ok || b.version != t.BotVersion {
		return Result{}, temporal.NewApplicationErrorWithOptions(
			fmt.Sprintf("이 워커에 없는 처리기 정의: %s@%s", t.BotID, t.BotVersion), ErrTypeVersion,
			temporal.ApplicationErrorOptions{NextRetryDelay: versionRetry})
	}
	limit := min(time.Duration(t.Budget.TimeoutSeconds)*time.Second, time.Until(t.Deadline))
	if limit <= 0 {
		return Result{}, failure(ErrTypeTimeout, "deadline이 지난 작업")
	}
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	go heartbeat(limited)
	input, err := t.Input.Load(ctx, r.Bodies)
	if errors.Is(err, task.ErrNoBodies) {
		return Result{}, failure(ErrTypeTask, "%v", err)
	}
	if err != nil {
		return Result{}, err
	}

	// 처리기가 포인터로 게시 대상이나 표시를 고쳐도 아래의 checkOutput은 받은 작업과 비교한다.
	given := t
	if input != nil {
		given.Input = new(*input)
	}
	if t.ReplyTo != nil {
		given.ReplyTo = new(*t.ReplyTo)
	}
	noted, notes := runrecord.Begin(limited)
	d := &delegation{allowed: b.agent, answer: answer}
	out, proposals, err := call(context.WithValue(noted, delegationKey{}, d), b.handler, given)
	part, partErr := notes.Partial()
	err = errors.Join(err, partErr)

	// 오류 문구에는 본문의 값이 들어갈 수 있어 고객 데이터를 다루는 실행은 종류만 남긴다.
	detail := func(err error) string {
		if t.DataScope == "internal" {
			return err.Error()
		}
		return "data_scope가 " + t.DataScope + "라 내용을 남기지 않음"
	}
	var panicked *panicError
	switch {
	case errors.As(err, &panicked):
		activity.GetLogger(ctx).Error("처리기 패닉", "task_id", t.TaskID, "error", detail(err), "stack", string(panicked.stack))
		return Result{}, failureWith(part, ErrTypePanic, "처리기 패닉: %s", detail(err))
	case errors.Is(limited.Err(), context.DeadlineExceeded):
		return Result{}, failureWith(part, ErrTypeTimeout, "실행 시간이 %s를 넘음", limit.Round(time.Millisecond))
	case err != nil && ctx.Err() != nil: // 워크플로가 취소했거나 워커가 멈추는 중
		return Result{}, ctx.Err()
	case errors.Is(err, errOneJob):
		return Result{}, failureWith(part, ErrTypeDelegate, "%v", errOneJob)
	case d.asked != nil && partErr == nil:
		if !errors.Is(err, ErrDelegated) { // 맡긴 답을 보지 않고 만든 결과를 쓰지 않는다
			return Result{}, failureWith(part, ErrTypeDelegate, "일을 맡긴 처리기가 ErrDelegated로 끝나지 않음")
		}
		return Result{Job: d.asked, Partial: part}, nil
	case err != nil:
		return Result{}, temporal.NewApplicationError(detail(err), ErrTypeHandler, part)
	case answer != nil && !d.read:
		return Result{}, failureWith(part, ErrTypeDelegate, "다시 불린 처리기가 맡긴 일의 답을 읽지 않음")
	}
	err = checkOutput(t, out)
	if err == nil && d.read && !slices.Contains(out.BodyOrigins, task.OriginAgentSandbox) {
		err = &task.MismatchError{Field: "body_origins"}
	}
	if err != nil {
		return Result{}, failureWith(part, ErrTypeOutput, "처리기의 출력을 쓸 수 없음: %s", detail(err))
	}
	return Result{Output: out, Proposals: proposals, Partial: part}, nil
}

func failure(kind, format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), kind, nil)
}

func failureWith(part runrecord.Partial, kind, format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), kind, nil, part)
}

type panicError struct {
	value any
	stack []byte
}

func (e *panicError) Error() string { return fmt.Sprint(e.value) }

// call은 처리기의 패닉을 오류로 바꾼다. SDK에 맡기면 같은 버그를 다시 시도한다.
func call(ctx context.Context, h Handler, t task.Task) (out task.Output, proposals []ProposedAction, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = &panicError{v, debug.Stack()}
		}
	}()
	return h.Handle(ctx, t)
}

// heartbeat는 서버가 죽은 워커를 일찍 알아차리고 워크플로의 취소가 처리기에 닿게 한다.
func heartbeat(ctx context.Context) {
	tick := time.NewTicker(heartbeatTimeout / 3)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			activity.RecordHeartbeat(ctx)
		}
	}
}

// checkOutput은 출력이 이 작업의 것이고 output.v1에 맞는지 본다. 스키마는 읽을 때 검사된다.
func checkOutput(t task.Task, out task.Output) error {
	if err := task.CheckOutput(t, out); err != nil {
		return err
	}
	data, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, new(task.Output))
}
