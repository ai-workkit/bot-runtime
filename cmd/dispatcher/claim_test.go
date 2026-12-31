package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestCleanClaims(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var out lockedBuffer
		var at []time.Duration
		began := time.Now()
		clean := func(ctx context.Context) (int, error) {
			at = append(at, time.Since(began))
			switch len(at) {
			case 1:
				return 1, errors.New("저장소 연결 실패")
			case 2: // 응답 없는 저장소
				<-ctx.Done()
				return 0, ctx.Err()
			case 3:
				return 2, nil
			}
			cancel() // 정리하는 중에 멈추라는 신호를 받는다
			return 0, ctx.Err()
		}
		cleanClaims(ctx, clean, slog.New(slog.NewTextHandler(&out, nil)))
		if len(at) != 4 || at[0] != 0 || at[1] != cleanEvery || at[2] != 2*cleanEvery || at[3] != 3*cleanEvery {
			t.Errorf("정리한 시각 %v", at)
		}
		if log := out.String(); strings.Count(log, "level=ERROR") != 2 || !strings.Contains(log, "level=INFO") || !strings.Contains(log, "deleted=2") {
			t.Errorf("로그\n%s", log)
		}
	})
}
