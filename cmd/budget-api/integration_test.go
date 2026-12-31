//go:build integration

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ai-workkit/bot-runtime/internal/testenv"
)

// 프로세스가 GitHub 토큰의 워크플로로 봇을 정하고 그 봇의 정의로 상한을 지킨다. 멈추라는 신호를 받으면 0으로 끝난다.
func TestRun(t *testing.T) {
	db, err := pgx.ParseConfig(testenv.As(t, testenv.Postgres(t, "../../migrations"), "bot_budget_api"))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"PGHOST": db.Host, "PGPORT": strconv.Itoa(int(db.Port)), "PGUSER": db.User, "PGDATABASE": db.Database, "PGSSLMODE": "disable",
	} {
		t.Setenv(name, value)
	}
	i := newIssuer(t)
	values := env(t, i.url)
	if err := os.WriteFile(values["BUDGET_API_DATABASE_PASSWORD_FILE"], []byte(db.Password+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(context.WithoutCancel(t.Context()))
	defer stop()
	r, w := io.Pipe()
	code := make(chan int, 1)
	go func() {
		code <- run(ctx, lookup(values), external(i), w)
		_ = w.Close()
	}()
	lines := bufio.NewScanner(r)
	var started struct{ Address string }
	if !lines.Scan() || json.Unmarshal(lines.Bytes(), &started) != nil || started.Address == "" {
		t.Fatalf("주소가 없는 첫 줄 %q: %v", lines.Text(), lines.Err())
	}
	var logs strings.Builder
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for lines.Scan() {
			logs.WriteString(lines.Text() + "\n")
		}
	}()

	send := func(method, path, token, body string, status int, want string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+started.Address+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		if got, err := io.ReadAll(res.Body); err != nil || res.StatusCode != status || string(got) != want {
			t.Errorf("%s %s: %d %s, %v. 기대값 %d %s", path, body, res.StatusCode, got, err, status, want)
		}
	}
	const runs, calls, usage, unauthenticated = "/v1/budget/runs", "/v1/budget/calls", "/v1/budget/usage", `{"error":"unauthenticated"}`
	token := i.token(t, nil)
	stranger := i.token(t, map[string]any{"repository": "example-org/service2"})
	call := `{"run_id":"100-1","call_id":"%","provider":"example-provider","model":"example-model","input_tokens":100,"max_output_tokens":900}`

	send("GET", "/healthz", "", "", 200, "")
	send("POST", runs, "", `{"run_id":"100-1"}`, 401, unauthenticated)
	send("POST", runs, stranger, `{"run_id":"100-1"}`, 401, unauthenticated)
	send("POST", runs, token, `{"run_id":"100-1"}`, 200, `{}`) // 거부한 두 요청을 세지 않았다
	send("POST", runs, token, `{"run_id":"101-1"}`, 403, `{"error":"budget_exceeded","reason":"daily_runs"}`)
	send("POST", calls, token, strings.Replace(call, "%", "a", 1), 200, `{"max_output_tokens":900}`)
	send("POST", calls, token, strings.Replace(call, "%", "b", 1), 403, `{"error":"budget_exceeded","reason":"run_tokens"}`)
	send("POST", usage, token, `{"run_id":"100-1","call_id":"a","usage":{"input_tokens":100,"output_tokens":50}}`, 200, `{}`)

	stop()
	if got := <-code; got != 0 {
		t.Errorf("종료 코드 %d", got)
	}
	<-drained
	if strings.Contains(logs.String(), token) || strings.Contains(logs.String(), stranger) || !strings.Contains(logs.String(), "service2") {
		t.Errorf("로그에 토큰이 있거나 거부한 저장소가 없음: %s", logs.String())
	}
}
