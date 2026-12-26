package budget

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func TestBegin(t *testing.T) {
	for name, c := range map[string]struct {
		left  time.Duration
		err   error
		want  string
		calls int
	}{
		"시작":           {left: time.Minute, calls: 1},
		"상한":           {left: time.Minute, err: temporal.NewNonRetryableApplicationError("상한", Exceeded, nil), want: Exceeded, calls: 1},
		"지난 deadline":  {left: -time.Second, want: "task_timeout"},
		"남은 시간이 없는 실행": {left: 0, want: "task_timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			var got []string
			env.RegisterActivityWithOptions(func(_ context.Context, botID, runID string) error {
				got = append(got, botID+" "+runID)
				return c.err
			}, activity.RegisterOptions{Name: StartActivity})
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				return Begin(ctx, "helper", "helper:github:d-1", workflow.Now(ctx).Add(c.left))
			})
			err := env.GetWorkflowError()
			app, _ := errors.AsType[*temporal.ApplicationError](err)
			if c.want == "" && err != nil || c.want != "" && (app == nil || app.Type() != c.want) {
				t.Errorf("오류 %v, 기대값 %q", err, c.want)
			}
			if len(got) != c.calls || c.calls == 1 && got[0] != "helper helper:github:d-1" {
				t.Errorf("부른 인자 %q", got)
			}
		})
	}
}

// DB 오류는 다시 시도하는 오류라 Begin을 멈추는 것은 deadline뿐이다.
func TestBegin_StopsRetryingAtDeadline(t *testing.T) {
	const left = time.Minute
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	calls := 0
	env.RegisterActivityWithOptions(func(context.Context, string, string) error {
		calls++
		return errors.New("DB 연결 실패")
	}, activity.RegisterOptions{Name: StartActivity})
	start := env.Now()
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		return Begin(ctx, "helper", "helper:github:d-1", workflow.Now(ctx).Add(left))
	})
	if err := env.GetWorkflowError(); err == nil || calls < 2 {
		t.Errorf("오류 %v, 부른 횟수 %d", err, calls)
	}
	// 다음 시도가 deadline을 넘으면 기다리지 않으므로 마지막 대기 간격만큼 일찍 끝날 수 있다
	if waited := env.Now().Sub(start).Round(time.Second); waited > left || waited < left-slotPollMax {
		t.Errorf("%s 동안 시도함, 기대값 %s~%s", waited, left-slotPollMax, left)
	}
}
