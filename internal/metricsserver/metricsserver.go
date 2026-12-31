// Package metricsserver는 Prometheus가 읽어 가는 /metrics를 연다.
package metricsserver

import (
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Serve는 metrics를 address의 /metrics에 낸다. 주소를 열지 못하면 오류다.
func Serve(address string, metrics http.Handler) (stop func(), err error) {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(listener); err != http.ErrServerClosed {
			slog.Error("지표 서버가 멈춤", "err", err)
		}
	}()
	return func() {
		_ = server.Close()
		<-done
	}, nil
}
