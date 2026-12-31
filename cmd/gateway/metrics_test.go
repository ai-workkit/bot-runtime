package main

import (
	"io"
	"net/http"
	"testing"

	"github.com/ai-workkit/bot-runtime/internal/sdkmetrics/metricstest"
)

// 주소가 없어도 관문은 시작하고, 이미 쓰는 주소면 시작하지 않는다.
func TestServeMetrics(t *testing.T) {
	answer := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `up{source="x"} 1`+"\n") })
	t.Setenv(metricsAddress, "")
	stop, err := serveMetrics(answer)
	if err != nil {
		t.Fatal(err)
	}
	stop()

	address := metricstest.FreeAddress(t)
	t.Setenv(metricsAddress, address)
	if stop, err = serveMetrics(answer); err != nil {
		t.Fatal(err)
	}
	defer stop()
	metricstest.Await(t, address, "up", "} 1")
	if _, err := serveMetrics(answer); err == nil {
		t.Error("이미 쓰는 주소를 오류 없이 받음")
	}
}
