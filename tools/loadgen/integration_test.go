//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-workkit/bot-runtime/internal/testenv"
)

// 실제 관문 실행 파일을 gateway.env로 띄워 Postgres의 행까지 확인한다. 수치의 크기는 보지 않는다.
func TestRun_RealGateway(t *testing.T) {
	database := testenv.Postgres(t, "../../migrations")
	u, err := url.Parse(database)
	if err != nil {
		t.Fatal(err)
	}
	password := func(role string) string {
		r, err := url.Parse(testenv.As(t, database, role))
		if err != nil {
			t.Fatal(err)
		}
		p, _ := r.User.Password()
		return p
	}
	tmp := t.TempDir()
	file := func(name, text string) string {
		path := filepath.Join(tmp, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	binary := filepath.Join(tmp, "gateway")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../../cmd/gateway").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	if err := free.Close(); err != nil {
		t.Fatal(err)
	}
	collector := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer collector.Close()
	for key, value := range map[string]string{
		"PGHOST": u.Hostname(), "PGPORT": u.Port(), "PGDATABASE": strings.TrimPrefix(u.Path, "/"), "PGSSLMODE": "disable",
		"PGUSER": "bot_dispatcher", "PGPASSWORD": password("bot_dispatcher"),
	} {
		t.Setenv(key, value)
	}

	setup := filepath.Join(tmp, "it's setup") // 따옴표와 공백이 있어도 gateway.env를 읽는다
	cmd := exec.Command("sh", "-euc", `until [ -e "$1/gateway.env" ]; do sleep 0.1; done; . "$1/gateway.env"; exec "$2"`, "sh", setup, binary)
	cmd.Env = append(os.Environ(), "PGUSER=bot_gateway", "PGPASSWORD=",
		"GATEWAY_LISTEN="+address,
		"GATEWAY_DATABASE_PASSWORD_FILE="+file("password", password("bot_gateway")),
		// 관문이 시작할 때 요구하는 값이다. 이 출처로는 보내지 않는다.
		"GATEWAY_JIRA_SECRET_FILE="+file("jira", "unused"), "GATEWAY_JIRA_SITE=example.atlassian.net", "GATEWAY_JIRA_PROJECTS=LOAD",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="+collector.URL+"/v1/traces")
	var log bytes.Buffer
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		if err := cmd.Wait(); err != nil {
			t.Errorf("관문 종료 %v", err)
		}
		if t.Failed() {
			t.Logf("관문 로그\n%s", log.String())
		}
	}()

	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"gateway", "-dir", setup, "-url", "http://" + address,
		"-conns", "2,4", "-dur", "1s", "-runs", "1", "-wait", (30 * time.Second).String()}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("종료 코드 %d\n%s%s", code, stdout.String(), stderr.String())
	}
	sources := map[string]int{}
	for line := range bytes.Lines(stdout.Bytes()) {
		var r Result
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		sources[r.Source]++
		if !r.usable() || r.Resent == 0 || r.Rows != r.Acks-r.Resent {
			t.Errorf("%+v", r)
		}
	}
	if len(sources) != 2 || sources["slack"] != 2 || sources["github"] != 2 {
		t.Errorf("출처별 결과 수 %v", sources)
	}
}
