package telemetry

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/gateway/daily"
)

// 지표 이름. 대시보드와 경보가 읽으므로 바꾸면 bot-deploy도 함께 바꾼다. 뜻은 docs/design/tasks/rt-gw-record.md 「지표」.
const (
	metricReceived = "bot_gateway_received_total"
	metricAck      = "bot_gateway_ack_seconds"
)

// ackBuckets의 3과 10은 Slack과 GitHub이 응답을 기다리는 시간이다. 나머지는 설계 값이다.
var ackBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 3, 5, 10}

// metrics의 이름표는 출처와 결과뿐이다. 둘 다 코드에 있는 값이라 요청이 시계열을 늘리지 못한다.
type metrics struct {
	registry *prometheus.Registry
	received *prometheus.CounterVec
	ack      *prometheus.HistogramVec
}

func newMetrics() *metrics {
	m := &metrics{
		registry: prometheus.NewRegistry(),
		received: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: metricReceived, Help: "관문이 받아 끝낸 요청과 envelope 수",
		}, []string{"source", "result"}),
		ack: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: metricAck, Help: "받은 때부터 출처에 성공으로 답할 때까지의 시간(초)", Buckets: ackBuckets,
		}, []string{"source"}),
	}
	m.registry.MustRegister(m.received, m.ack)
	// 0부터 있어야 처음 한 건도 increase에 나온다
	for _, source := range []string{event.SourceSlack, event.SourceGitHub, event.SourceJira} {
		m.ack.WithLabelValues(source)
		for _, result := range daily.Results {
			m.received.WithLabelValues(source, string(result))
		}
	}
	return m
}

func (m *metrics) end(source string, result daily.Result, took time.Duration) {
	m.received.WithLabelValues(source, string(result)).Inc()
	// 성공으로 답하지 않은 것은 뺀다. 서명이 틀린 요청은 저장하지 않아 빨리 끝나므로 넣으면 p99가 좋아 보인다.
	refused := result == daily.Error || result == daily.RejectedSignature ||
		result == daily.RejectedSize && source != event.SourceSlack // Slack에는 너무 큰 이벤트도 ack한다
	if !refused {
		m.ack.WithLabelValues(source).Observe(took.Seconds())
	}
}

// Metrics는 관문 지표와 more를 Prometheus 형식으로 답한다.
func (r *Recorder) Metrics(more ...prometheus.Collector) http.Handler {
	registry := prometheus.NewRegistry()
	registry.MustRegister(more...)
	return promhttp.HandlerFor(prometheus.Gatherers{r.metrics.registry, registry}, promhttp.HandlerOpts{})
}
