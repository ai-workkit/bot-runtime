package gcmetrics_test

import (
	"maps"
	"runtime"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ai-workkit/bot-runtime/internal/gcmetrics"
)

// 이름은 ADR-0001 부록의 식과 같아야 한다. 고르지 않은 지표가 하나라도 나오면 실패한다.
func TestNew(t *testing.T) {
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(gcmetrics.New())
	pauses := func() (count uint64) {
		t.Helper()
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		types := map[string]string{}
		for _, f := range families {
			types[f.GetName()] = f.GetType().String()
			if h := f.GetMetric()[0].GetHistogram(); h != nil {
				count = h.GetSampleCount()
			} else if f.GetMetric()[0].GetCounter().GetValue() <= 0 {
				t.Errorf("%s가 0", f.GetName())
			}
		}
		want := map[string]string{
			"go_sched_pauses_total_gc_seconds":          "HISTOGRAM",
			"go_cpu_classes_gc_total_cpu_seconds_total": "COUNTER",
			"go_cpu_classes_total_cpu_seconds_total":    "COUNTER",
		}
		if !maps.Equal(types, want) {
			t.Errorf("지표 %v, 기대값 %v", types, want)
		}
		return count
	}
	runtime.GC()
	before := pauses()
	runtime.GC()
	if after := pauses(); after <= before {
		t.Errorf("GC 뒤의 멈춤 수 %d, 앞의 수 %d. 늘어야 함", after, before)
	}
}
