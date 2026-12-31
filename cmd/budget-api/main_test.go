package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-workkit/bot-runtime/internal/oidcbearer"
)

// env는 필수 환경 변수를 모두 채운 값이다. DB에는 닿지 않는다.
func env(t *testing.T, issuer string) map[string]string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"password": "test-password\n",
		"budget":   "max_steps_per_run: 50\nspike: {days: 7, multiplier: 5, min_tokens: 200000}\nprices: [{provider: example-provider, name: example-model, input: 1, cache_read: 0.1, cache_write: 2, output: 5}]\n",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]string{
		"BUDGET_API_LISTEN_ADDRESS":         "127.0.0.1:0",
		"BUDGET_API_DATABASE_PASSWORD_FILE": filepath.Join(dir, "password"),
		"BUDGET_API_BUDGET_FILE":            filepath.Join(dir, "budget"),
		"BUDGET_API_OIDC_ISSUER_URL":        issuer,
		"BUDGET_API_OIDC_AUDIENCE":          audience,
		"BUDGET_API_REPOSITORIES":           " example-org/other, " + caller + " ",
		"BOTS_DIR":                          botsDir(t, map[string]string{"review-bot": definition}),
	}
}

func lookup(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

// external은 netout.New 대신 테스트용 발급자의 인증서를 믿는 클라이언트를 준다.
func external(i issuer) func(...string) (*http.Client, error) {
	return func(endpoints ...string) (*http.Client, error) {
		if len(endpoints) != 1 || endpoints[0] != i.url {
			return nil, errors.New("발급자가 아닌 주소")
		}
		return i.client, nil
	}
}

// 주소를 비롯한 필수 값이 하나라도 없으면 받는 주소를 열지 않고 끝난다. 기본값은 없다.
func TestRun_MissingSettings(t *testing.T) {
	refuse := func(...string) (*http.Client, error) {
		t.Error("설정이 빠졌는데 발급자를 부르려 함")
		return nil, errors.New("부르면 안 됨")
	}
	full := env(t, "https://issuer.example.com")
	for missing := range full {
		values := map[string]string{}
		for key, value := range full {
			values[key] = value
		}
		values[missing] = " "
		var stderr bytes.Buffer
		if code := run(t.Context(), lookup(values), refuse, &stderr); code != 2 {
			t.Errorf("%s가 빔: 종료 코드 %d, 기대값 2", missing, code)
		}
		for key := range full {
			if got := strings.Contains(stderr.String(), key); got != (key == missing) {
				t.Errorf("%s가 비었을 때 %s가 출력에 있음 %v: %s", missing, key, got, stderr.String())
			}
		}
	}
}

func TestRun_StartFailures(t *testing.T) {
	i := newIssuer(t)
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ key, value, want string }{
		"빈 비밀번호 파일":     {"BUDGET_API_DATABASE_PASSWORD_FILE", empty, "비어 있음"},
		"예산 설정 오류":      {"BUDGET_API_BUDGET_FILE", empty, "budget: "},
		"허용하지 않은 발급자":   {"BUDGET_API_OIDC_ISSUER_URL", "https://other.example.com", "발급자가 아닌 주소"},
		"형식이 틀린 저장소":    {"BUDGET_API_REPOSITORIES", caller + ",example-org", "BUDGET_API_REPOSITORIES"},
		"모든 저장소를 뜻하는 값": {"BUDGET_API_REPOSITORIES", "example-org/*", "BUDGET_API_REPOSITORIES"},
	} {
		t.Run(name, func(t *testing.T) {
			values := env(t, i.url)
			values[c.key] = c.value
			var stderr bytes.Buffer
			if code := run(t.Context(), lookup(values), external(i), &stderr); code != 1 || !strings.Contains(stderr.String(), c.want) {
				t.Errorf("종료 코드 %d, 출력 %s", code, stderr.String())
			}
		})
	}
}

// DB에 닿지 못하면 받지 않고 끝난다. 발급자에 보내는 요청에는 시간 상한이 있다.
func TestRun_NoDatabase(t *testing.T) {
	t.Setenv("PGHOST", "127.0.0.1")
	t.Setenv("PGPORT", "1")
	t.Setenv("PGUSER", "nobody")
	i := newIssuer(t)
	var stderr bytes.Buffer
	if code := run(t.Context(), lookup(env(t, i.url)), external(i), &stderr); code != 1 || strings.Contains(stderr.String(), "수신 시작") {
		t.Errorf("종료 코드 %d, 출력 %s", code, stderr.String())
	}
	if i.client.Timeout != oidcbearer.Timeout {
		t.Errorf("발급자 요청의 시간 상한 %v", i.client.Timeout)
	}
}
