package propose

import (
	"context"
	"fmt"

	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
)

type history interface {
	GetWorkflowHistory(ctx context.Context, workflowID, runID string, isLongPoll bool, filter enums.HistoryEventFilterType) client.HistoryEventIterator
}

// taskOf는 디스패처가 쓴 자리에서만 실행의 작업을 읽는다. 읽는 자리의 표는 docs/design/tasks/rt-wltoken.md 「서명 키는 디스패처에만」.
func (s *Submitter) taskOf(ctx context.Context, run workflow.Execution) (task.Task, error) {
	events, started, err := s.open(ctx, run.ID, run.RunID)
	if err == nil && started.GetContinuedExecutionRunId() != "" { // 이어진 실행의 입력은 워커가 썼다
		events, started, err = s.open(ctx, run.ID, started.GetFirstExecutionRunId())
	}
	if err != nil {
		return task.Task{}, err
	}
	if started.GetParentWorkflowExecution() != nil || started.GetContinuedExecutionRunId() != "" {
		return task.Task{}, fail(ErrTypeRun, "디스패처나 Schedule이 시작한 실행이 아님")
	}
	if len(started.GetInput().GetPayloads()) == 0 {
		return s.scheduled(events)
	}
	var t task.Task
	if err := s.config.Payloads.FromPayloads(started.GetInput(), &t); err != nil {
		return task.Task{}, fmt.Errorf("propose: 시작 이벤트의 작업: %w", err)
	}
	if t.TaskID != run.ID { // 워크플로 ID는 암호화되지 않는다. 다른 실행의 암호문을 옮겨 넣은 입력이 걸린다
		return task.Task{}, fail(ErrTypeRun, "이 실행의 작업이 아님")
	}
	return t, nil
}

func (s *Submitter) open(ctx context.Context, id, runID string) (client.HistoryEventIterator, *historypb.WorkflowExecutionStartedEventAttributes, error) {
	events := s.config.History.GetWorkflowHistory(ctx, id, runID, false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	first, err := events.Next()
	if err != nil {
		return nil, nil, fmt.Errorf("propose: 실행 기록: %w", err)
	}
	return events, first.GetWorkflowExecutionStartedEventAttributes(), nil
}

// scheduled는 디스패처의 활동이 만든 예약 작업을 찾는다. 봇 워커도 같은 이름의 활동을 자기 큐에서 돌릴 수 있어 큐를 함께 본다.
func (s *Submitter) scheduled(events client.HistoryEventIterator) (task.Task, error) {
	ours := map[int64]bool{} // 디스패처의 큐로 보낸 활동의 이벤트 id
	for events.HasNext() {
		e, err := events.Next()
		if err != nil {
			return task.Task{}, fmt.Errorf("propose: 실행 기록: %w", err)
		}
		if a := e.GetActivityTaskScheduledEventAttributes(); a != nil {
			ours[e.GetEventId()] = a.GetActivityType().GetName() == schedule.Activity && a.GetTaskQueue().GetName() == schedule.TaskQueue
		}
		done := e.GetActivityTaskCompletedEventAttributes()
		if done == nil || !ours[done.GetScheduledEventId()] {
			continue
		}
		var t task.Task
		if err := s.config.Payloads.FromPayloads(done.GetResult(), &t); err != nil {
			return task.Task{}, fmt.Errorf("propose: 예약 작업: %w", err)
		}
		return t, nil
	}
	return task.Task{}, fail(ErrTypeRun, "시작 이벤트에도 예약 활동에도 작업이 없음")
}
