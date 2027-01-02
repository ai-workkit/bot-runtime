// Package runtask는 Temporal 실행 기록에서 디스패처가 쓴 작업을 읽는다. 워커가 쓴 값은 믿지 않는다.
// 읽는 자리의 표는 docs/design/tasks/rt-wltoken.md 「서명 키는 디스패처에만」.
package runtask

import (
	"context"
	"fmt"
	"time"

	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
)

// History는 실행 기록을 읽는 곳이다. client.Client가 구현한다.
type History interface {
	GetWorkflowHistory(ctx context.Context, workflowID, runID string, isLongPoll bool, filter enums.HistoryEventFilterType) client.HistoryEventIterator
}

// RefusedError는 디스패처가 시작한 실행이 아니거나 기록에 찾는 값이 없을 때의 오류다. 다시 읽어도 같다.
type RefusedError struct{ Reason string }

func (e *RefusedError) Error() string { return e.Reason }

// Reader는 실행 기록을 읽는다. Payloads는 기록을 풀 변환기다.
type Reader struct {
	History  History
	Payloads converter.DataConverter
}

// Task는 디스패처가 쓴 자리에서만 실행의 작업을 읽는다.
func (r Reader) Task(ctx context.Context, run workflow.Execution) (task.Task, error) {
	events, started, err := r.open(ctx, run.ID, run.RunID)
	if err == nil && started.GetContinuedExecutionRunId() != "" { // 이어진 실행의 입력은 워커가 썼다
		events, started, err = r.open(ctx, run.ID, started.GetFirstExecutionRunId())
	}
	if err != nil {
		return task.Task{}, err
	}
	if started.GetParentWorkflowExecution() != nil || started.GetContinuedExecutionRunId() != "" {
		return task.Task{}, &RefusedError{"디스패처나 Schedule이 시작한 실행이 아님"}
	}
	if len(started.GetInput().GetPayloads()) == 0 {
		return r.scheduled(events)
	}
	var t task.Task
	if err := r.Payloads.FromPayloads(started.GetInput(), &t); err != nil {
		return task.Task{}, fmt.Errorf("시작 이벤트의 작업: %w", err)
	}
	if t.TaskID != run.ID { // 워크플로 ID는 암호화되지 않는다. 다른 실행의 암호문을 옮겨 넣은 입력이 걸린다
		return task.Task{}, &RefusedError{"이 실행의 작업이 아님"}
	}
	return t, nil
}

// FirstOn은 이 실행이 queue로 활동을 처음 보낸 시각이다. 서버가 적은 값이고 활동을 다시 시도해도 같다.
func (r Reader) FirstOn(ctx context.Context, run workflow.Execution, queue string) (time.Time, error) {
	events := r.History.GetWorkflowHistory(ctx, run.ID, run.RunID, false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for events.HasNext() {
		e, err := events.Next()
		if err != nil {
			return time.Time{}, fmt.Errorf("실행 기록: %w", err)
		}
		if a := e.GetActivityTaskScheduledEventAttributes(); a != nil && a.GetTaskQueue().GetName() == queue {
			return e.GetEventTime().AsTime(), nil
		}
	}
	return time.Time{}, &RefusedError{"이 실행이 봇의 활동을 부르지 않음"}
}

func (r Reader) open(ctx context.Context, id, runID string) (client.HistoryEventIterator, *historypb.WorkflowExecutionStartedEventAttributes, error) {
	events := r.History.GetWorkflowHistory(ctx, id, runID, false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	first, err := events.Next()
	if err != nil {
		return nil, nil, fmt.Errorf("실행 기록: %w", err)
	}
	return events, first.GetWorkflowExecutionStartedEventAttributes(), nil
}

// scheduled는 디스패처의 활동이 만든 예약 작업을 찾는다. 봇 워커도 같은 이름의 활동을 자기 큐에서 돌릴 수 있어 큐를 함께 본다.
func (r Reader) scheduled(events client.HistoryEventIterator) (task.Task, error) {
	ours := map[int64]bool{} // 디스패처의 큐로 보낸 활동의 이벤트 id
	for events.HasNext() {
		e, err := events.Next()
		if err != nil {
			return task.Task{}, fmt.Errorf("실행 기록: %w", err)
		}
		if a := e.GetActivityTaskScheduledEventAttributes(); a != nil {
			ours[e.GetEventId()] = a.GetActivityType().GetName() == schedule.Activity && a.GetTaskQueue().GetName() == schedule.TaskQueue
		}
		done := e.GetActivityTaskCompletedEventAttributes()
		if done == nil || !ours[done.GetScheduledEventId()] {
			continue
		}
		var t task.Task
		if err := r.Payloads.FromPayloads(done.GetResult(), &t); err != nil {
			return task.Task{}, fmt.Errorf("예약 작업: %w", err)
		}
		return t, nil
	}
	return task.Task{}, &RefusedError{"시작 이벤트에도 예약 활동에도 작업이 없음"}
}
