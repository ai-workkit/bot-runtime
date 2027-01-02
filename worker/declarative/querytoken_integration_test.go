//go:build integration

package declarative

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	"github.com/ai-workkit/bot-runtime/codec"
	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/internal/testenv"
	"github.com/ai-workkit/bot-runtime/model"
	"github.com/ai-workkit/bot-runtime/querytoken"
	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/wltoken"
)

// runWithToken은 task.v1 워크플로처럼 봇의 활동이 도는 동안 토큰을 부탁받는다.
func runWithToken(ctx workflow.Context, t task.Task) (Result, error) {
	stop, err := querytoken.Serve(ctx)
	if err != nil {
		return Result{}, err
	}
	defer stop()
	return Execute(ctx, t)
}

// beating은 실제 자리처럼 도는 동안 heartbeat를 보낸다. 취소는 heartbeat의 응답으로 활동에 닿는다.
type beating struct{}

func (beating) Hold(ctx context.Context, _ string, run func(context.Context) error) error {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Second):
				activity.RecordHeartbeat(ctx)
			}
		}
	}()
	return run(ctx)
}

// issued는 실제 디스패처의 발급 활동과 봇 워커를 띄우고 작업 하나를 시작한다. 받은 토큰을 got에 모은다.
func (o *ontology) issued(t *testing.T, dir string, payloads *codec.Codec, m model.Client, got *[]string) (client.Client, client.WorkflowRun) {
	t.Helper()
	settings := filepath.Join(t.TempDir(), "settings.json")
	write(t, settings, `{"values": {}}`)
	defs, err := dispatch.OpenDefinitions(dir, settings)
	if err != nil {
		t.Fatal(err)
	}
	c, reader := client.Client(nil), converter.GetDefaultDataConverter()
	if payloads == nil {
		c = testenv.Temporal(t)
	} else {
		reader = payloads.DataConverter()
		if c, err = payloads.Dial(t.Context(), os.Getenv, testenv.TemporalOptions(t)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
	}
	ask := querytoken.Ask(c)
	runner, err := New(Config{
		BotsDir: dir, Queue: queue, Models: map[string]model.Client{"anthropic": m}, Slots: beating{}, Daily: new(meter),
		Queries: &Queries{Proxy: o.launcher(t), Token: func(ctx context.Context, j task.Task) (wltoken.Token, error) {
			token, err := ask(ctx, j)
			*got = append(*got, token.Compact())
			return token, err
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	bot, dispatcher := worker.New(c, queue, worker.Options{}), worker.New(c, schedule.TaskQueue, worker.Options{DisableWorkflowWorker: true})
	bot.RegisterWorkflow(runWithToken)
	runner.Register(bot)
	bot.RegisterActivityWithOptions(func(context.Context, string, string) (bool, error) { return true, nil }, activity.RegisterOptions{Name: "budget.acquire_slot"})
	bot.RegisterActivityWithOptions(func(context.Context, string) error { return nil }, activity.RegisterOptions{Name: "budget.release_slot"})
	(&querytoken.Minter{Signer: o.signer, History: c, Payloads: reader, Index: defs.Index}).Register(dispatcher)
	for _, w := range []worker.Worker{bot, dispatcher} {
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Stop)
	}
	j := job(t, dir)
	run, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{ID: j.TaskID, TaskQueue: queue, WorkflowExecutionTimeout: time.Minute}, runWithToken, j)
	if err != nil {
		t.Fatal(err)
	}
	return c, run
}

func events(t *testing.T, c client.Client, run client.WorkflowRun) *history.History {
	t.Helper()
	h := new(history.History)
	for list := c.GetWorkflowHistory(t.Context(), run.GetID(), run.GetRunID(), false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT); list.HasNext(); {
		e, err := list.Next()
		if err != nil {
			t.Fatal(err)
		}
		h.Events = append(h.Events, e)
	}
	return h
}

// 디스패처가 실제 실행 기록을 보고 준 토큰으로 질의가 온톨로지에 닿는다. 코덱이 없어도 이력에 토큰이 없고, 다시 시도한 활동의 토큰도 같은 때에 끝난다.
func TestExecute_QueryTokenFromDispatcher(t *testing.T) {
	keyring := filepath.Join(t.TempDir(), "keyring.json")
	write(t, keyring, `{"write":"a","keys":{"a":"`+strings.Repeat("A", 43)+`="}}`)
	encrypted, err := codec.Load(keyring)
	if err != nil {
		t.Fatal(err)
	}
	for name, payloads := range map[string]*codec.Codec{"코덱 없음": nil, "코덱": encrypted} {
		t.Run(name, func(t *testing.T) {
			o := newOntology(t, twoEndpoints)
			dir := bots(t, "tools: [read_issue]", "tools: [slow_endpoints]")
			m := &script{replies: []func() (model.Response, error){
				breaks(model.Usage{}, &model.Error{Status: 529, Kind: "overloaded_error", Retryable: true}), asks("slow_endpoints", `{"min_hours":48}`), says("답"),
			}}
			var tokens []string
			c, run := o.issued(t, dir, payloads, m, &tokens)
			var got Result
			if err := run.Get(t.Context(), &got); err != nil {
				t.Fatal(err)
			}
			if len(o.asked) != 1 || len(got.Output.EvidenceRefs) != 2 {
				t.Errorf("온톨로지가 답한 요청 %q, 근거 %q", o.asked, got.Output.EvidenceRefs)
			}
			if len(tokens) != 2 || tokens[0] == tokens[1] {
				t.Fatalf("받은 토큰 %d개", len(tokens))
			}
			first, firstErr := o.verifier.Verify(tokens[0], time.Now())
			second, err := o.verifier.Verify(tokens[1], time.Now())
			if firstErr != nil || err != nil || first.ExpiresAt != second.ExpiresAt || !slices.Equal(second.Queries, []string{"slow-endpoints"}) {
				t.Errorf("claim %+v, %+v, %v, %v", first, second, firstErr, err)
			}
			o.wantClean(t)

			h := events(t, c, run)
			wire, err := proto.Marshal(h)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(wire, []byte(querytoken.Update)) || payloads == nil && !bytes.Contains(wire, []byte("outside-user")) {
				t.Fatal("이력에서 값을 찾는 방법이 틀림")
			}
			for _, token := range tokens {
				for _, part := range append(strings.Split(token, "."), token, filepath.Base(o.dir)) {
					if bytes.Contains(wire, []byte(part)) {
						t.Errorf("이력에 토큰의 일부나 경로가 있음: %d자", len(part))
					}
				}
			}
			if payloads == nil {
				replayer := worker.NewWorkflowReplayer()
				replayer.RegisterWorkflow(runWithToken)
				if err := replayer.ReplayWorkflowHistory(nil, h); err != nil {
					t.Errorf("재생: %v", err)
				}
			}
		})
	}
}

// waits는 취소될 때까지 답하지 않는 모델이다.
type waits struct{ called chan struct{} }

func (w waits) Generate(ctx context.Context, _ model.Request) (model.Response, error) {
	close(w.called)
	<-ctx.Done()
	return model.Response{}, ctx.Err()
}

// 취소한 실행도 토큰 파일과 프록시를 남기지 않는다.
func TestExecute_CancelRemovesToken(t *testing.T) {
	o := newOntology(t, twoEndpoints)
	m := waits{make(chan struct{})}
	var tokens []string
	c, run := o.issued(t, bots(t, "tools: [read_issue]", "tools: [slow_endpoints]"), nil, m, &tokens)
	select {
	case <-m.called:
	case <-time.After(30 * time.Second):
		t.Fatal("모델을 부르지 않음")
	}
	held, err := filepath.Glob(filepath.Join(o.dir, "q-*", "token"))
	if err != nil || len(held) != 1 {
		t.Fatalf("도는 중의 토큰 파일 %q, %v", held, err)
	}
	var seen launched
	data, err := os.ReadFile(filepath.Join(o.dir, "launched.json"))
	if err == nil {
		err = json.Unmarshal(data, &seen)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CancelWorkflow(t.Context(), run.GetID(), run.GetRunID()); err != nil {
		t.Fatal(err)
	}
	if err := run.Get(t.Context(), nil); err == nil {
		t.Error("취소한 실행이 성공함")
	}
	o.wantClean(t)
	if !errors.Is(syscall.Kill(seen.PID, 0), syscall.ESRCH) {
		t.Error("취소했는데 프록시가 남음")
	}
}
