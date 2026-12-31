package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/ai-workkit/bot-runtime/publish/document"
)

// 측정값이 아닌 설계 값이다.
const (
	documentEvery   = 2 * time.Second // 정책 승인은 30분 안에 게시까지 끝나야 한다
	documentBackoff = time.Minute     // 승인 게이트가 답하지 못하는 동안 늘리는 간격의 상한
	documentTimeout = time.Minute     // 한 번에 채우는 시간
)

type documents interface {
	Fill(ctx context.Context, fetch func(context.Context, string) (document.Answer, error)) error
}

// fillDocuments는 ctx가 끝날 때까지 게시기가 부탁한 승인 문서를 채운다. 실패가 이어지면 간격을 두 배씩 늘린다.
func fillDocuments(ctx context.Context, log *slog.Logger, d documents, fetch func(context.Context, string) (document.Answer, error), every time.Duration) {
	wait := every
	for {
		fillCtx, cancel := context.WithTimeout(ctx, documentTimeout)
		err := d.Fill(fillCtx, fetch)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			wait = min(2*wait, documentBackoff)
			log.Error("승인 문서를 채우지 못해 다시 함", "err", err.Error(), "wait", wait.String())
		} else {
			wait = every
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// startDocuments는 채우기를 시작한다. 돌려준 함수는 멈추고 기다린다.
func startDocuments(ctx context.Context, log *slog.Logger, d documents, fetch func(context.Context, string) (document.Answer, error)) func() {
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	running.Go(func() { fillDocuments(ctx, log, d, fetch, documentEvery) })
	return func() {
		cancel()
		running.Wait()
	}
}
