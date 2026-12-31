package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/ai-workkit/bot-runtime/claim"
	"github.com/ai-workkit/bot-runtime/codec"
)

// 측정값이 아닌 설계 값이다.
const (
	cleanEvery   = 6 * time.Hour // 하루에 한 번 이상 끝나야 하므로 실패해도 그날 다시 부를 수 있게 둔다
	cleanTimeout = 5 * time.Minute
)

// openClaims는 큰 본문의 저장소를 연다. 설정이 없으면 nil이고 128KiB를 넘는 이벤트는 작업이 되지 않는다.
func openClaims(ctx context.Context, getenv func(string) string, payloads *codec.Codec, databaseURL string) (*claim.Store, error) {
	bucket, err := claim.ReadBucket(getenv)
	if err != nil || bucket == nil {
		return nil, err
	}
	return claim.Open(ctx, databaseURL, payloads, *bucket)
}

// cleanClaims는 시작할 때 한 번, 그 뒤 ctx가 끝날 때까지 cleanEvery마다 지난 본문을 지운다.
func cleanClaims(ctx context.Context, clean func(context.Context) (deleted int, err error), log *slog.Logger) {
	ticker := time.NewTicker(cleanEvery)
	defer ticker.Stop()
	for ctx.Err() == nil {
		limited, cancel := context.WithTimeout(ctx, cleanTimeout)
		deleted, err := clean(limited)
		cancel()
		switch {
		case err == nil:
			log.Info("지난 본문 정리", "deleted", deleted)
		case ctx.Err() == nil: // 종료하며 끊은 정리는 다음에 뜬 프로세스가 이어서 한다
			log.Error("경보 claim: 지난 본문을 정리하지 못해 다음 주기에 다시 함", "deleted", deleted, "error", err)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}
