//go:build integration

package main

import (
	"encoding/json/jsontext"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-runtime/codec"
	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/internal/sdkmetrics/metricstest"
	"github.com/ai-workkit/bot-runtime/internal/testenv"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

// 기록 워커를 SIGKILL해도 끝난 실행의 기록은 이미 나가 있고, 보내지 못한 기록은 다시 띄운 워커가 보낸다.
func TestRecordWorker_KilledKeepsRecords(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "worker")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte("max_total_concurrency: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, endpoint := receiver(t)
	o, keyring := testenv.TemporalOptions(t), keyringFile(t)
	payloads, err := codec.Load(keyring)
	if err != nil {
		t.Fatal(err)
	}
	c, err := payloads.Dial(t.Context(), os.Getenv, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	start := func() (kill func()) {
		cmd := exec.Command(bin)
		cmd.Env = append(os.Environ(), "TEMPORAL_ADDRESS="+o.HostPort, "TEMPORAL_NAMESPACE="+o.Namespace, codec.KeyringFileEnv+"="+keyring,
			"WORKER_TASK_QUEUE="+runrecord.TaskQueue, "BOTS_DIR="+dir, tracesEndpoint+"="+endpoint, metricsAddress+"="+metricstest.FreeAddress(t))
		cmd.Stderr = t.Output()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait() // 강제로 끝냈으므로 늘 오류다
		}
	}

	caller := worker.New(c, "itest-caller", worker.Options{})
	caller.RegisterWorkflowWithOptions(func(ctx workflow.Context, job task.Task) error {
		return runrecord.Execute(ctx, job, func(workflow.Context) (jsontext.Value, error) { return nil, nil })
	}, workflow.RegisterOptions{Name: "record"})
	if err := caller.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(caller.Stop)
	run := func(id string) client.WorkflowRun {
		now := time.Now().UTC().Truncate(time.Second)
		r, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{ID: "helper:github:" + id, TaskQueue: "itest-caller", WorkflowExecutionTimeout: 2 * time.Minute}, "record", task.Task{
			TaskID: "helper:github:" + id, BotID: "helper", BotVersion: "0123456789abcdef", Trigger: task.TriggerHuman, OnBehalfOf: "github:example-org/operator", DataScope: "internal",
			EventRef: task.EventRef{Source: event.SourceGitHub, Tenant: "example-org", Type: "issue_comment.created", DedupeKey: id, ReceivedAt: now, InboxID: 1},
			Deadline: now.Add(time.Hour), Budget: task.Budget{MaxTokens: 1000, TimeoutSeconds: 60},
			TraceParent: "00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01", Input: &task.Input{BodyRole: "data", BodyOrigin: "github_webhook", Body: jsontext.Value(`{}`)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	once := func(traces int) {
		t.Helper()
		times := got.traces()
		for id, counts := range times {
			if len(counts) != 1 || counts[0] != 1 {
				t.Errorf("trace %s의 span마다 받은 횟수 %v, 기대값은 루트 한 번", id, counts)
			}
		}
		if len(times) != traces {
			t.Errorf("기록 %d건, 기대값 %d", len(times), traces)
		}
	}

	kill := start()
	defer func() { kill() }()
	if err := run("d-1").Get(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	kill()
	once(1)

	// 수신기가 받지 않는 동안 죽는다
	got.mu.Lock()
	got.fail = []int{http.StatusInternalServerError, http.StatusInternalServerError}
	got.mu.Unlock()
	kill = start()
	second := run("d-2")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		got.mu.Lock()
		left := len(got.fail)
		got.mu.Unlock()
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("기록 워커가 다시 시도하지 않음")
		}
	}
	kill()
	once(1)
	kill = start()
	if err := second.Get(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	once(2)
}
