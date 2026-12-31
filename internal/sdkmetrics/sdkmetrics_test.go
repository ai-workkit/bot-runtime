package sdkmetrics_test

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/bot-runtime/internal/sdkmetrics"
	"github.com/ai-workkit/bot-runtime/internal/sdkmetrics/metricstest"
)

// 이름과 라벨 값은 bot-deploy의 수집 목록과 기록 규칙이 읽는 것과 같아야 한다.
func TestServe(t *testing.T) {
	address := metricstest.FreeAddress(t)
	metrics, stop, err := sdkmetrics.Serve(address)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	tagged := metrics.WithTags(map[string]string{"task_queue": "domain-docs-team"})
	tagged.Timer("temporal_activity_schedule_to_start_latency").Record(20 * time.Millisecond)
	tagged.Counter("temporal_activity_execution_failed").Inc(1)
	const queue = `task_queue="domain-docs-team"`
	metricstest.Await(t, address, "temporal_activity_schedule_to_start_latency_seconds_bucket", queue, `le="0.05"`, "} 1")
	metricstest.Await(t, address, "temporal_activity_execution_failed_total", queue, "} 1")

	if _, _, err := sdkmetrics.Serve(address); err == nil {
		t.Error("이미 쓰는 주소를 오류 없이 받음")
	}
}

// 워커, 디스패처, 게시기의 /metrics에 GC 지표가 함께 나온다. 이름은 ADR-0001 부록의 식과 같아야 한다.
func TestServe_GCMetrics(t *testing.T) {
	address := metricstest.FreeAddress(t)
	_, stop, err := sdkmetrics.Serve(address)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	want := map[string]string{
		"go_sched_pauses_total_gc_seconds":          "histogram",
		"go_cpu_classes_gc_total_cpu_seconds_total": "counter",
		"go_cpu_classes_total_cpu_seconds_total":    "counter",
	}
	got := metricstest.Types(t, address)
	maps.DeleteFunc(got, func(name, _ string) bool { return !strings.HasPrefix(name, "go_") })
	if !maps.Equal(got, want) {
		t.Errorf("지표 %v, 기대값 %v", got, want)
	}
}
