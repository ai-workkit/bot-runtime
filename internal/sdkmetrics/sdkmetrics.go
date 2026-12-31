// Package sdkmetrics는 Temporal SDK 지표와 GC 지표를 Prometheus 형식으로 낸다. 워커, 디스패처, 게시기가 같이 쓴다.
package sdkmetrics

import (
	"log/slog"
	"time"

	prom "github.com/prometheus/client_golang/prometheus"
	"github.com/uber-go/tally/v4"
	"github.com/uber-go/tally/v4/prometheus"
	"go.temporal.io/sdk/client"
	sdktally "go.temporal.io/sdk/contrib/tally"

	"github.com/ai-workkit/bot-runtime/internal/gcmetrics"
	"github.com/ai-workkit/bot-runtime/internal/metricsserver"
)

// DefaultAddress는 bot-deploy의 Prometheus가 모으는 포트다.
const DefaultAddress = "0.0.0.0:9090"

// Serve는 SDK 지표와 GC 지표를 address의 /metrics에 낸다. 주소를 열지 못하면 오류다.
// 이름과 라벨은 bot-deploy docs/design/temporal.md 「워커가 맞출 것」을 따른다. 경보와 대시보드가 이 이름을 읽는다.
func Serve(address string) (metrics client.MetricsHandler, stop func(), err error) {
	registry := prom.NewRegistry()
	registry.MustRegister(gcmetrics.New())
	reporter := prometheus.NewReporter(prometheus.Options{
		Registerer:       registry,
		DefaultTimerType: prometheus.HistogramTimerType,
		// 기본 동작은 panic이다. 지표 하나 때문에 프로세스를 멈추지 않는다
		OnRegisterError: func(err error) { slog.Error("지표를 등록하지 못함", "err", err) },
	})
	// SDK의 기본값은 -를 _로 바꿔 큐 이름이 서버 지표와 달라진다
	sanitize := sdktally.PrometheusSanitizeOptions
	sanitize.ValueCharacters.Characters = []rune{'_', '-'}
	scope, closer := tally.NewRootScope(tally.ScopeOptions{
		CachedReporter: reporter, Separator: prometheus.DefaultSeparator, SanitizeOptions: &sanitize,
	}, time.Second)

	stopServer, err := metricsserver.Serve(address, reporter.HTTPHandler())
	if err != nil {
		_ = closer.Close()
		return nil, nil, err
	}
	return sdktally.NewMetricsHandler(sdktally.NewPrometheusNamingScope(scope)), func() {
		stopServer()
		_ = closer.Close()
	}, nil
}
