package guardproxy

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const deadWorker = "GUARDPROXY_TEST_DEAD_WORKER"

// worker는 dir을 잡고 token으로 프록시를 띄운 채 멈춰 있는 워커다.
func worker(dir string) {
	l, err := newTestLauncher(dir)
	if err == nil {
		_, err = l.Own()
	}
	if err == nil {
		_, _, err = l.Start(context.Background(), []string{"q"}, "aaaa.bbbb.cccc")
	}
	if err != nil {
		_, _ = os.Stdout.WriteString("실패: " + err.Error() + "\n")
		os.Exit(1)
	}
	_, _ = os.Stdout.WriteString("준비\n")
	select {}
}

// newTestLauncher의 프록시는 준비됐다는 줄만 남기고 기다리는 셸이다.
func newTestLauncher(dir string) (*Launcher, error) {
	guard, config := filepath.Join(dir, "guard"), filepath.Join(dir, "config.toml")
	script := "#!/bin/sh\necho 'bot-guard: proxy: listening x' >&2\nexec /bin/sleep 20\n"
	if err := errors.Join(os.WriteFile(guard, []byte(script), 0o700), //nolint:gosec // 실행 파일이라 0700이다
		os.WriteFile(config, []byte("[upstreams.ontology]\n[[tools]]\nname = \"q\"\n"), 0o600)); err != nil {
		return nil, err
	}
	return NewLauncher(guard, config, dir)
}

// 워커가 SIGKILL로 죽으면 토큰 파일이 남는다. 다음에 뜬 워커가 지우고, 살아 있는 워커의 것은 지우지 않는다.
func TestOwn_ClearsAfterDeadWorker(t *testing.T) {
	if dir := os.Getenv(deadWorker); dir != "" {
		worker(dir)
	}
	dir, err := os.MkdirTemp("/tmp", "own")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := newTestLauncher(dir)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOwn_ClearsAfterDeadWorker$") //nolint:gosec // 테스트 자신이다
	cmd.Env = append(os.Environ(), deadWorker+"="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "준비\n" {
		t.Fatalf("워커 %q, %v", line, err)
	}
	tokens := func() []string {
		found, err := filepath.Glob(filepath.Join(dir, runPrefix+"*", "token"))
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	held := tokens()
	if len(held) != 1 {
		t.Fatalf("토큰 파일 %q", held)
	}
	if _, err := l.Own(); err == nil || !strings.Contains(err.Error(), "다른 워커가 쓰는") || !slices.Equal(tokens(), held) {
		t.Errorf("살아 있는 워커의 디렉터리: 오류 %v, 토큰 파일 %q", err, tokens())
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if !slices.Equal(tokens(), held) {
		t.Fatal("죽은 워커의 토큰 파일이 이미 없어 지우는 것을 볼 수 없음")
	}
	release, err := l.Own()
	if err != nil {
		t.Fatal(err)
	}
	if left, err := filepath.Glob(filepath.Join(dir, runPrefix+"*")); err != nil || len(left) > 0 {
		t.Errorf("남은 디렉터리 %q, %v", left, err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if release, err = l.Own(); err != nil {
		t.Fatalf("놓은 뒤 다시 잡지 못함: %v", err)
	}
	if err := release(); err != nil {
		t.Error(err)
	}
}
