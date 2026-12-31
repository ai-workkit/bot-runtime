//go:build integration

package workflow

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/internal/testenv"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/worker/agent"
)

// serve는 처리기와 에이전트를 서로 다른 큐의 워커로 띄우고 작업을 시작한다. DB를 쓰는 활동과 게시, 기록은 가짜다.
func (a *asking) serve(t *testing.T) (c client.Client, run client.WorkflowRun, posted chan task.Output) {
	t.Helper()
	c, posted = testenv.Temporal(t), make(chan task.Output, 1)
	fake := func(w worker.Worker, name string, f any) {
		w.RegisterActivityWithOptions(f, activity.RegisterOptions{Name: name})
	}
	for queue, register := range map[string]func(worker.Worker){
		botQueue: func(w worker.Worker) {
			Definitions{Dir: a.bots}.Register(w)
			fake(w, budget.StartActivity, func(context.Context, string, string) error { return nil })
			a.handlers.Register(w)
		},
		agent.TaskQueue:     func(w worker.Worker) { a.agents.Register(w) },
		runrecord.TaskQueue: func(w worker.Worker) { fake(w, "runrecord.write", func(runrecord.Partial) error { return nil }) },
		publish.TaskQueue: func(w worker.Worker) {
			fake(w, publish.OutputActivity, func(_ task.Task, o task.Output) (publish.Receipt, error) {
				posted <- o
				return publish.Receipt{Ref: "900"}, nil
			})
		},
	} {
		w := worker.New(c, queue, worker.Options{DisableWorkflowWorker: queue != botQueue})
		register(w)
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Stop)
	}
	run, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{ID: a.job.TaskID, TaskQueue: botQueue}, dispatch.WorkflowType, a.job)
	if err != nil {
		t.Fatal(err)
	}
	return c, run, posted
}

// 처리기가 맡긴 일이 다른 큐의 에이전트 활동을 거쳐 돌아온다. 그 이력은 같은 코드로 재생된다.
func TestTask_HandlerDelegates(t *testing.T) {
	a := newAsking(t, says(`{"text":"답"}`))
	c, run, posted := a.serve(t)
	if err := run.Get(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if o := <-posted; o.Body != `{"text":"답"}` || a.handler.asks != 2 || a.daily.calls != 1 {
		t.Errorf("게시 %+v, 처리기 호출 %d번, 예약 %d번", o, a.handler.asks, a.daily.calls)
	}
	history := new(historypb.History)
	for events := c.GetWorkflowHistory(t.Context(), run.GetID(), run.GetRunID(), false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT); events.HasNext(); {
		e, err := events.Next()
		if err != nil {
			t.Fatal(err)
		}
		history.Events = append(history.Events, e)
	}
	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflowWithOptions(Run, workflow.RegisterOptions{Name: dispatch.WorkflowType})
	options := worker.ReplayWorkflowHistoryOptions{OriginalExecution: workflow.Execution{ID: run.GetID(), RunID: run.GetRunID()}}
	if err := replayer.ReplayWorkflowHistoryWithOptions(nil, history, options); err != nil {
		t.Error(err)
	}
}

// 실행을 취소하면 도는 CLI가 끝난 뒤에 워크플로가 끝난다. 취소는 heartbeat의 응답으로 온다.
func TestTask_CancelReachesDelegatedAgent(t *testing.T) {
	marks := t.TempDir()
	started, stopped := filepath.Join(marks, "started"), filepath.Join(marks, "stopped")
	a := newAsking(t, "trap 'touch "+stopped+"; exit 143' TERM\ntouch "+started+"\nwhile :; do sleep 0.1; done")
	c, run, _ := a.serve(t)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("CLI가 시작하지 않음")
		}
	}
	if err := c.CancelWorkflow(t.Context(), run.GetID(), run.GetRunID()); err != nil {
		t.Fatal(err)
	}
	if err := run.Get(t.Context(), nil); !temporal.IsCanceledError(err) {
		t.Errorf("오류 %v, 기대값은 취소", err)
	}
	if _, err := os.Stat(stopped); err != nil || a.handler.asks != 1 {
		t.Errorf("CLI가 멈추기 전에 워크플로가 끝남: %v, 처리기 호출 %d번", err, a.handler.asks)
	}
}
