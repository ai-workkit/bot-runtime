package main

import (
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/ai-workkit/bot-runtime/runrecord"
)

// newRecordWorker는 모든 큐의 실행 기록을 내보내는 활동 워커를 만든다. 모델 키와 데이터베이스가 필요 없다.
func newRecordWorker(c client.Client, tracer trace.Tracer, botsDir string) (worker.Worker, error) {
	recorder, err := newRecorder(tracer, botsDir)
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

// newRecorder는 활동을 다시 시도해도 실행 하나가 trace 하나로 남는 기록 활동을 만든다. tracer는 newProvider의 것이어야 한다.
func newRecorder(tracer trace.Tracer, botsDir string) (*runrecord.Recorder, error) {
	recorder, err := runrecord.New(botsDir, tracer)
	if err != nil {
		return nil, err
	}
	recorder.StableIDs = true
	return recorder, nil
}
