package workflow

import (
	"context"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"

	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/querytoken"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

// 처리기와 선언형 활동이 도는 동안만 토큰을 부탁할 수 있다. 게시하는 동안에는 받지 않는다.
func TestRun_ServesQueryToken(t *testing.T) {
	for _, botID := range []string{"deploy-verify", "doc-answer"} {
		t.Run(botID, func(t *testing.T) {
			j := job(botID)
			h := newHarness(t, j)
			h.env.RegisterActivityWithOptions(func(context.Context, []byte) ([]byte, error) { return []byte("sealed"), nil },
				activity.RegisterOptions{Name: querytoken.Activity})
			ask := func() (result string) {
				answer := make(chan string, 1)
				h.env.UpdateWorkflow(querytoken.Update, "", &testsuite.TestUpdateCallback{
					OnAccept:   func() {},
					OnReject:   func(err error) { answer <- errType(err) },
					OnComplete: func(any, error) { answer <- "받음" },
				}, make([]byte, 32))
				select {
				case result = <-answer:
				case <-time.After(10 * time.Second):
					result = "답이 없음"
				}
				return result
			}
			var during, after string
			h.bot = func(j task.Task) (task.Output, runrecord.Partial, []handler.ProposedAction, error) {
				during = ask()
				return output(t, j, "답"), runrecord.Partial{}, nil, nil
			}
			h.publish = func(context.Context) (publish.Receipt, error) {
				after = ask()
				return publish.Receipt{Ref: "900"}, nil
			}
			if err := h.run(&j, State{}); err != nil {
				t.Fatal(err)
			}
			if during != "받음" || after != querytoken.ErrTypeClosed {
				t.Errorf("활동이 도는 동안 %q, 게시하는 동안 %q", during, after)
			}
		})
	}
}
