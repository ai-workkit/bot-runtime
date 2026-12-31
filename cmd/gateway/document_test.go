package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ai-workkit/bot-runtime/publish/document"
)

type fillFunc func(ctx context.Context) error

func (f fillFunc) Fill(ctx context.Context, _ func(context.Context, string) (document.Answer, error)) error {
	return f(ctx)
}

// 실패가 이어지면 1분까지 간격을 늘리고, 풀리면 처음 간격으로 돌아온다. 멈추라는 신호는 기다리는 중에도 듣는다.
func TestFillDocuments_Backoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var at []time.Duration
		var out bytes.Buffer
		stop := startDocuments(t.Context(), slog.New(slog.NewTextHandler(&out, nil)), fillFunc(func(ctx context.Context) error {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("기한이 없음")
			}
			at = append(at, time.Since(start))
			if len(at) <= 6 {
				return errors.New("승인 게이트가 답하지 않음")
			}
			return nil
		}), nil)
		time.Sleep(4 * time.Minute)
		stop()
		stopped := len(at)
		time.Sleep(time.Minute)
		if stopped < 9 {
			t.Fatalf("%d번만 부름: %v", stopped, at)
		}
		var gaps []time.Duration
		for i := 1; i < 9; i++ {
			gaps = append(gaps, at[i]-at[i-1])
		}
		if want := []time.Duration{4e9, 8e9, 16e9, 32e9, 60e9, 60e9, 2e9, 2e9}; !slices.Equal(gaps, want) {
			t.Errorf("간격 %v, 기대값 %v", gaps, want)
		}
		if len(at) != stopped || strings.Count(out.String(), "승인 문서를 채우지 못해") != 6 {
			t.Errorf("멈춘 뒤 %d번 더 부름, 로그 %s", len(at)-stopped, out.String())
		}
	})
}

// 승인 문서는 Slack 앱이 없는 관문도 채운다. 설정이 틀리면 시작하지 않는다.
func TestLoadConfig_Documents(t *testing.T) {
	setConfig(t)
	if c, err := loadConfig(); err != nil || c.documents != nil {
		t.Errorf("설정이 없을 때 %v, %v", c.documents, err)
	}
	t.Setenv(approvalURL, "https://approval.example.com")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), approvalKeyFile) {
		t.Errorf("키 없이 받음: %v", err)
	}
	t.Setenv(approvalKeyFile, secretPath(t, strings.Repeat("0b", 32)))
	if c, err := loadConfig(); err != nil || c.documents == nil || len(c.slack) != 0 {
		t.Errorf("%v, %v", c.documents, err)
	}
	t.Setenv(approvalURL, "http://approval.example.com")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), approvalURL) {
		t.Errorf("평문 주소를 받음: %v", err)
	}
}
