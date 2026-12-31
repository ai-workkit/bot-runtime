//go:build integration

package propose

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-runtime/codec"
	"github.com/ai-workkit/bot-runtime/internal/testenv"
	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
)

// proposing은 제안 하나를 내는 워크플로다. given이 nil이면 예약 실행이다. again이면 한 번 이어진 실행이 다른 작업을 넘겨 낸다.
func proposing(ctx workflow.Context, given *task.Task, again bool) (Receipt, error) {
	t := given
	if t == nil {
		planned, err := schedule.Task(ctx)
		if err != nil {
			return Receipt{}, err
		}
		t = &planned
	}
	if again {
		forged := *t
		forged.OnBehalfOf = "slack:T0/U0ADMIN"
		return Receipt{}, workflow.NewContinueAsNewError(ctx, proposing, &forged, false)
	}
	return Submit(ctx, *t, issue())
}

// 암호화한 실제 실행 기록에서 이벤트, 이어진 실행, 예약 실행의 작업을 읽는다. 첫 응답이 503이어도 같은 제안을 다시 낸다.
func TestSubmit_RealHistory(t *testing.T) {
	x := index(t)
	keyring := filepath.Join(t.TempDir(), "keyring.json")
	if err := os.WriteFile(keyring, []byte(`{"write":"a","keys":{"a":"`+strings.Repeat("A", 43)+`="}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	payloads, err := codec.Load(keyring)
	if err != nil {
		t.Fatal(err)
	}
	c, err := payloads.Dial(t.Context(), os.Getenv, testenv.TemporalOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	event, planned := job(x, "work-bot"), daily(x)
	o := serve(t, answer{503, map[string]any{"code": "proposal_unavailable"}}, answer{200, gate(t, issue(), "")})
	f := newFixture(t, x, event, o.URL)
	f.config.History, f.config.Payloads = c, payloads.DataConverter()

	bots, dispatcher := worker.New(c, "bots", worker.Options{}), worker.New(c, schedule.TaskQueue, worker.Options{})
	bots.RegisterWorkflow(proposing)
	f.Register(dispatcher)
	dispatcher.RegisterActivityWithOptions(func(context.Context) (task.Task, error) { return planned, nil }, activity.RegisterOptions{Name: schedule.Activity})
	for _, w := range []worker.Worker{bots, dispatcher} {
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Stop)
	}
	start := func(id string, args ...any) client.WorkflowRun {
		t.Helper()
		run, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{
			ID: id, TaskQueue: "bots", WorkflowExecutionTimeout: time.Minute, WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
		}, "proposing", args...) // Schedule처럼 인자 없이도 시작한다
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	for _, run := range []struct {
		name, id string
		args     []any
		want     task.Task
		requests int
	}{
		{"이벤트", event.TaskID, []any{&event, false}, event, 2},
		{"이어진 실행", event.TaskID, []any{&event, true}, event, 1},
		{"예약", "ops-board:schedule:daily-2026", nil, planned, 1},
	} {
		t.Run(run.name, func(t *testing.T) {
			before := len(o.seen)
			var r Receipt
			if err := start(run.id, run.args...).Get(t.Context(), &r); err != nil {
				t.Fatal(err)
			}
			got := o.seen[before:]
			if len(got) != run.requests || r.ProposalID != proposal1 || r.Card == nil || r.Card.Task.TaskID != run.want.TaskID {
				t.Fatalf("요청 %d건, 결과 %+v", len(got), r)
			}
			for _, sent := range got {
				claims, err := f.verifier.Verify(strings.TrimPrefix(sent.token, "Bearer "), time.Now())
				if err != nil || claims.Subject != "bot:"+run.want.BotID || claims.OnBehalfOf != run.want.OnBehalfOf {
					t.Errorf("claim %+v, %v", claims, err)
				}
				if !reflect.DeepEqual(sent.body, got[0].body) {
					t.Error("다시 보낸 제안이 다름")
				}
			}
		})
	}
	t.Run("내는 동안 취소", func(t *testing.T) {
		o.mu.Lock() // 응답을 미룬다
		run := start(event.TaskID, &event, false)
		before := len(o.seen)
		time.Sleep(2 * time.Second) // 활동이 요청을 보낼 시간
		if err := c.CancelWorkflow(t.Context(), run.GetID(), run.GetRunID()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		o.mu.Unlock()
		var r Receipt
		if err := run.Get(t.Context(), &r); err != nil || r.ProposalID != proposal1 || len(o.seen) != before+1 {
			t.Errorf("%+v, %v, 요청 %d건", r, err, len(o.seen)-before)
		}
	})
	// 토큰은 디스패처 밖으로 나가지 않는다.
	events := c.GetWorkflowHistory(t.Context(), event.TaskID, "", false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for events.HasNext() {
		e, err := events.Next()
		if err != nil {
			t.Fatal(err)
		}
		done := e.GetActivityTaskCompletedEventAttributes()
		if done == nil {
			continue
		}
		var r raw
		if err := payloads.DataConverter().FromPayloads(done.GetResult(), &r); err != nil {
			t.Fatal(err)
		}
		for _, sent := range o.seen {
			if strings.Contains(string(r), strings.TrimPrefix(sent.token, "Bearer ")) {
				t.Error("실행 기록에 토큰이 있음")
			}
		}
	}
}

// raw는 활동 결과의 JSON 그대로다.
type raw []byte

func (r *raw) UnmarshalJSON(data []byte) error { *r = append((*r)[:0], data...); return nil }
