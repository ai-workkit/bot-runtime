package main

import (
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"go.temporal.io/sdk/testsuite"
	"google.golang.org/protobuf/proto"

	"github.com/ai-workkit/bot-record/record"

	"github.com/ai-workkit/bot-runtime/runrecord"
)

// received는 가짜 수신기가 받은 span이다. 값은 받은 횟수다.
type received struct {
	mu    sync.Mutex
	spans map[[2]string]int // trace id와 span id
	costs map[string]int    // langfuse.observation.cost_details
	fail  []int             // 앞에서부터 요청 하나에 하나씩 쓰는 응답 코드. 0은 받음, -1은 답하지 않음
}

func receiver(t *testing.T) (*received, string) {
	t.Helper()
	got := &received{spans: map[[2]string]int{}, costs: map[string]int{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var batch collector.ExportTraceServiceRequest
		if err == nil {
			err = proto.Unmarshal(body, &batch)
		}
		if err != nil {
			t.Errorf("OTLP 요청을 읽지 못함: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch status := got.next(); status {
		case 0:
			got.add(&batch)
		case -1:
			<-r.Context().Done()
		default:
			w.WriteHeader(status)
		}
	}))
	t.Cleanup(server.Close)
	return got, server.URL + "/v1/traces"
}

func (r *received) next() (status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.fail) > 0 {
		status, r.fail = r.fail[0], r.fail[1:]
	}
	return status
}

func (r *received) add(batch *collector.ExportTraceServiceRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, resource := range batch.ResourceSpans {
		for _, scope := range resource.ScopeSpans {
			for _, s := range scope.Spans {
				r.spans[[2]string{hex.EncodeToString(s.TraceId), hex.EncodeToString(s.SpanId)}]++
				for _, a := range s.Attributes {
					if a.Key == "langfuse.observation.cost_details" {
						r.costs[a.Value.GetStringValue()]++
					}
				}
			}
		}
	}
}

// traces는 trace마다 span을 받은 횟수다.
func (r *received) traces() map[string][]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := map[string][]int{}
	for id, n := range r.spans {
		m[id[0]] = append(m[id[0]], n)
	}
	return m
}

// recordActivity는 기록 활동을 한 번 시도하는 함수를 돌려준다.
func recordActivity(t *testing.T, endpoint string) func(task string, steps int) error {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte("max_total_concurrency: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recorder, err := newRecorder(t.Context(), getenv(map[string]string{tracesEndpoint: endpoint}), dir)
	if err != nil {
		t.Fatal(err)
	}
	env := new(testsuite.WorkflowTestSuite).NewTestActivityEnvironment()
	recorder.Register(env)
	start := time.Date(2026, 12, 31, 1, 2, 3, 4, time.UTC)
	return func(task string, steps int) error {
		data, err := json.Marshal(record.Run{
			Attrs: record.Span{
				record.BotID: "helper", record.BotVersion: "0123456789abcdef", record.Trigger: "human", record.TaskKey: task,
				record.ExecutionStatus: "success", record.DataScope: "internal",
			},
			Start: start, End: start.Add(time.Minute),
			Steps: slices.Repeat([]record.Step{{Name: "model", Start: start, End: start.Add(time.Second), Attrs: record.Span{
				record.ProviderName: "example", record.RequestModel: "example-model", record.CostUSD: 0.25,
			}}}, steps),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = env.ExecuteActivity("runrecord.write", runrecord.Partial{Run: jsontext.Value(data)})
		return err
	}
}

// 기록 활동을 다시 시도해도 Langfuse의 trace와 단계가 늘지 않는다. 다른 실행은 다른 trace다.
func TestRecorder_ResendKeepsOneTrace(t *testing.T) {
	got, endpoint := receiver(t)
	write := recordActivity(t, endpoint)
	for _, task := range []string{"helper:github:d-1", "helper:github:d-1", "helper:github:d-2"} {
		if err := write(task, 1); err != nil {
			t.Fatal(err)
		}
	}
	times, sent := got.traces(), map[int]int{}
	for trace, counts := range times {
		if len(counts) != 2 || counts[0] != counts[1] {
			t.Fatalf("trace %s의 span마다 받은 횟수 %v, 기대값은 루트와 단계 하나", trace, counts)
		}
		sent[counts[0]]++
	}
	if len(times) != 2 || sent[2] != 1 || sent[1] != 1 {
		t.Errorf("trace별로 받은 횟수 %v, 기대값은 두 번 받은 trace 하나와 한 번 받은 trace 하나", times)
	}
	if got.costs[`{"total":0.25}`] != 3 || len(got.costs) != 1 {
		t.Errorf("단계의 비용 %v", got.costs)
	}
}

// 수신기가 모두 받기 전에는 활동이 성공하지 않는다. 다시 시도하면 빠진 span 없이 trace 하나가 된다.
func TestRecorder_SucceedsOnlyWhenReceived(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT", "300") // ms. 답하지 않는 수신기를 기다리는 시간
	const batch = 512                                    // SDK가 한 요청에 담는 span 수
	for name, c := range map[string]struct {
		steps int
		fail  []int
	}{
		"오류 응답":          {1, []int{http.StatusInternalServerError}},
		"응답 없음":          {1, []int{-1}},
		"여러 요청 가운데 첫 요청": {batch + 100, []int{http.StatusInternalServerError}},
		"여러 요청 가운데 끝 요청": {batch + 100, []int{0, http.StatusInternalServerError}},
	} {
		t.Run(name, func(t *testing.T) {
			got, endpoint := receiver(t)
			write := recordActivity(t, endpoint)
			got.fail = c.fail
			if err := write("helper:github:d-1", c.steps); err == nil {
				t.Fatalf("받지 못한 기록을 성공으로 끝냄. 받은 trace %d개", len(got.traces()))
			}
			if err := write("helper:github:d-1", c.steps); err != nil {
				t.Fatal(err)
			}
			times := got.traces()
			for _, counts := range times {
				if len(counts) != c.steps+1 {
					t.Errorf("받은 span %d개, 기대값 %d", len(counts), c.steps+1)
				}
			}
			if len(times) != 1 {
				t.Errorf("trace %d개, 기대값 1", len(times))
			}
		})
	}
}

// 환경 이름이 없으면 속성을 보내지 않는다. Langfuse가 모르는 이름이면 워커가 시작하지 않는다.
func TestNewProvider_Environment(t *testing.T) {
	for name, want := range map[string]bool{"": true, "local": true, "Local 1": false, "langfuse-x": false} {
		provider, err := newProvider(t.Context(), getenv(map[string]string{
			tracesEndpoint: "http://127.0.0.1:1/v1/traces", tracesEnvironment: name,
		}))
		if (err == nil) != want {
			t.Errorf("%q: 오류 %v", name, err)
		}
		if err != nil {
			continue
		}
		_, span := provider.Tracer("").Start(t.Context(), "x") // 끝내지 않아 보내지 않는다
		value, ok := span.(sdktrace.ReadOnlySpan).Resource().Set().Value(attribute.Key("langfuse.environment"))
		if ok != (name != "") || value.AsString() != name {
			t.Errorf("%q: 환경 속성 %q, 있음 %t", name, value.AsString(), ok)
		}
	}
}
