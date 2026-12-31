package main

import (
	"context"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/ai-workkit/bot-runtime/runrecord"
)

// newRecordWorker는 모든 큐의 실행 기록을 내보내는 활동 워커를 만든다. 모델 키와 데이터베이스가 필요 없다.
func newRecordWorker(ctx context.Context, c client.Client, getenv func(string) string, botsDir string) (worker.Worker, error) {
	recorder, err := newRecorder(ctx, getenv, botsDir)
	if err != nil {
		return nil, err
	}
	w := worker.New(c, runrecord.TaskQueue, worker.Options{
		DisableWorkflowWorker: true,
		WorkerStopTimeout:     30 * time.Second, // 내보내던 기록을 끝낸다
	})
	recorder.Register(w)
	return w, nil
}

func newRecorder(ctx context.Context, getenv func(string) string, botsDir string) (*runrecord.Recorder, error) {
	return runrecord.NewConfirmed(ctx, botsDir, func(ctx context.Context) (*sdktrace.TracerProvider, error) {
		return newProvider(ctx, getenv)
	})
}
