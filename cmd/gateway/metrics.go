package main

import (
	"fmt"
	"net/http"
	"os"

	"github.com/ai-workkit/bot-runtime/internal/metricsserver"
)

// metricsAddress는 지표를 낼 주소를 담은 환경 변수다. 비면 열지 않는다.
const metricsAddress = "GATEWAY_METRICS_ADDRESS"

// serveMetrics는 웹훅과 다른 주소에 지표를 낸다. 웹훅 주소는 외부에서 닿는다.
func serveMetrics(metrics http.Handler) (stop func(), err error) {
	address := os.Getenv(metricsAddress)
	if address == "" {
		return func() {}, nil
	}
	if stop, err = metricsserver.Serve(address, metrics); err != nil {
		return nil, fmt.Errorf("%s: %w", metricsAddress, err)
	}
	return stop, nil
}
