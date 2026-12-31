// Package gcmetrics는 Go 런타임의 GC 멈춤과 GC가 쓴 CPU를 Prometheus 지표로 낸다.
// ADR-0001의 「다시 볼 조건」 2를 이 지표로 본다.
package gcmetrics

import (
	"regexp"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

var (
	all    = regexp.MustCompile(`.*`)
	chosen = regexp.MustCompile(`^/(sched/pauses/total/gc:seconds|cpu/classes/gc/total:cpu-seconds|cpu/classes/total:cpu-seconds)$`)
)

// New는 고른 세 지표만 내는 수집기를 만든다.
func New() prometheus.Collector {
	c := collector{base: map[string]bool{}, Collector: collectors.NewGoCollector(
		collectors.WithGoCollectorMemStatsMetricsDisabled(),
		collectors.WithoutGoCollectorRuntimeMetrics(all),
		collectors.WithGoCollectorRuntimeMetrics(collectors.GoRuntimeMetricsRule{Matcher: chosen}),
	)}
	base := collectors.NewGoCollector(
		collectors.WithGoCollectorMemStatsMetricsDisabled(), collectors.WithoutGoCollectorRuntimeMetrics(all))
	forward(base.Describe, func(d *prometheus.Desc) { c.base[d.String()] = true })
	return c
}

// collector는 NewGoCollector가 옵션과 관계없이 내는 지표(goroutine 수 등)를 뺀다.
type collector struct {
	prometheus.Collector
	base map[string]bool // 뺄 지표의 Desc
}

func (c collector) Collect(ch chan<- prometheus.Metric) {
	forward(c.Collector.Collect, func(m prometheus.Metric) {
		if !c.base[m.Desc().String()] {
			ch <- m
		}
	})
}

// forward는 send가 보내는 것을 하나씩 take에 넘긴다.
func forward[T any](send func(chan<- T), take func(T)) {
	ch := make(chan T)
	go func() {
		defer close(ch)
		send(ch)
	}()
	for v := range ch {
		take(v)
	}
}
