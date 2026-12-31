package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 예시의 재확인 날짜가 지난 뒤에도 테스트의 결과가 같도록 시각을 고정한다.
func TestMain(m *testing.M) {
	now = func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }
	os.Exit(m.Run())
}

func TestRun_WarnsWithoutFailing(t *testing.T) {
	dir := bots(t, "max_total_concurrency: 7\n")
	file := filepath.Join(dir, "doc-answer", "bot.yaml")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	expired := strings.Replace(string(data), "2027-06-30", "2026-12-31", 1)
	if err := os.WriteFile(file, []byte(expired), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	code := run([]string{"lint", dir}, &stdout, &stderr)
	if code != 0 || stdout.String() != "정의 3개 통과\n" {
		t.Errorf("code %d, stdout %q", code, stdout.String())
	}
	if got := stderr.String(); strings.Count(got, "\n") != 1 || !strings.HasPrefix(got, "경고: "+file+": /review_by: 재확인 날짜 2026-12-31이 지남") {
		t.Errorf("stderr %q", got)
	}
}
