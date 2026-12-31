package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/coreos/go-oidc/v3/oidc/oidctest"

	"github.com/ai-workkit/bot-runtime/botdef"
)

const (
	audience   = "bot-runtime-budget"
	caller     = "example-org/service"
	reviewYAML = "example-org/review-bot/.github/workflows/review.yml"
	commit     = "@0123456789abcdef0123456789abcdef01234567"
	definition = `id: %ID%
owner: platform-team
tier: core
enabled: true
kind: external
external: {runs_on: github_actions, workflow: example-org/review-bot/.github/workflows/review.yml}
triggers: []
models: [{provider: example-provider, name: example-model}]
tools: []
actions: []
output: {publish: none}
data_scope: internal
budget: {max_concurrency: 1, max_runs_per_day: 1, max_tokens_per_run: 1000, timeout: 20m, max_cost_per_day: 1}
`
)

// issuer는 GitHub 대신 토큰을 발급하는 테스트용 서버다.
type issuer struct {
	url    string
	key    *rsa.PrivateKey
	client *http.Client
}

func newIssuer(t *testing.T) issuer {
	t.Helper()
	key := newKey(t)
	s := &oidctest.Server{PublicKeys: []oidctest.PublicKey{{PublicKey: key.Public(), KeyID: "k1", Algorithm: oidc.RS256}}}
	server := httptest.NewTLSServer(s)
	t.Cleanup(server.Close)
	s.SetIssuer(server.URL)
	return issuer{server.URL, key, server.Client()}
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// claims는 통과하는 클레임에 edit을 적용한 JSON이다. 이름은 GitHub Actions 토큰의 것이다.
func (i issuer) claims(t *testing.T, edit map[string]any) string {
	t.Helper()
	claims := map[string]any{
		"iss": i.url, "aud": audience, "sub": "repo:" + caller + ":pull_request", "exp": time.Now().Add(5 * time.Minute).Unix(),
		"repository": caller, "workflow_ref": caller + "/.github/workflows/ci.yml@refs/pull/1/merge", "job_workflow_ref": reviewYAML + commit,
	}
	for key, value := range edit {
		claims[key] = value
	}
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (i issuer) token(t *testing.T, edit map[string]any) string {
	t.Helper()
	return oidctest.SignIDToken(i.key, "k1", oidc.RS256, i.claims(t, edit))
}

// botsDir은 정의 파일들을 쓴 상위 디렉터리다. 키는 봇 id다.
func botsDir(t *testing.T, defs map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"runtime.yaml": "max_total_concurrency: 10\ninternal_providers: []\n"}
	for id, text := range defs {
		files[filepath.Join(id, "bot.yaml")] = strings.Replace(text, "%ID%", id, 1)
	}
	for name, text := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func ask(authenticate func(*http.Request) (string, error), token string) (string, error) {
	r := httptest.NewRequest(http.MethodPost, "/v1/budget/runs", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return authenticate(r)
}

func TestAuthenticator(t *testing.T) {
	i := newIssuer(t)
	dir := botsDir(t, map[string]string{"review-bot": definition})
	authenticate, err := newAuthenticator(t.Context(), i.client, i.url, audience, dir, []string{"example-org/other", caller})
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]map[string]any{
		"커밋으로 고정":  nil,
		"브랜치":      {"job_workflow_ref": reviewYAML + "@refs/heads/main"},
		"@가 든 브랜치": {"job_workflow_ref": reviewYAML + "@refs/heads/a@b"},
		"태그":       {"job_workflow_ref": reviewYAML + "@refs/tags/v1"},
	} {
		if bot, err := ask(authenticate, i.token(t, edit)); bot != "review-bot" || err != nil {
			t.Errorf("%s: 봇 %q, 오류 %v", name, bot, err)
		}
	}

	for name, edit := range map[string]map[string]any{
		"다른 발급자":      {"iss": "https://other.example.com"},
		"다른 대상":       {"aud": "https://github.com/example-org"},
		"대상 없음":       {"aud": nil},
		"만료":          {"exp": time.Now().Add(-time.Minute).Unix()},
		"만료 시각 없음":    {"exp": nil},
		"허용하지 않은 저장소": {"repository": "example-org/service2"},
		"봇의 저장소는 부른 쪽이 아님":       {"repository": "example-org/review-bot"},
		"저장소 없음":                 {"repository": nil},
		"글자가 아닌 저장소":             {"repository": []string{caller}},
		"다른 워크플로":                {"job_workflow_ref": "example-org/review-bot/.github/workflows/collect.yml" + commit},
		"다른 저장소의 같은 워크플로":        {"job_workflow_ref": "attacker/review-bot/.github/workflows/review.yml" + commit},
		"부른 워크플로만 맞음":            {"job_workflow_ref": caller + "/.github/workflows/ci.yml" + commit, "workflow_ref": reviewYAML + commit},
		"job_workflow_ref 없음":    {"job_workflow_ref": nil},
		"ref 없음":                 {"job_workflow_ref": reviewYAML},
		"빈 ref":                  {"job_workflow_ref": reviewYAML + "@"},
		"이름이 이어지는 파일":            {"job_workflow_ref": reviewYAML + "@copy.yml@refs/heads/main"},
		"앞에 글자가 붙은 job_workflow": {"job_workflow_ref": "x" + reviewYAML + commit},
	} {
		if bot, err := ask(authenticate, i.token(t, edit)); bot != "" || err == nil {
			t.Errorf("%s: 봇 %q, 오류 %v", name, bot, err)
		}
	}
	if bot, err := ask(authenticate, oidctest.SignIDToken(newKey(t), "k1", oidc.RS256, i.claims(t, nil))); bot != "" || err == nil {
		t.Errorf("다른 키의 서명: 봇 %q, 오류 %v", bot, err)
	}
}

// 요청마다 정의를 다시 읽는다. 꺼진 봇이나 어느 봇인지 정할 수 없는 워크플로는 거부한다.
func TestAuthenticator_Definitions(t *testing.T) {
	i := newIssuer(t)
	replaced := func(from, to string) string {
		text := strings.Replace(definition, from, to, 1)
		if text == definition {
			t.Fatalf("정의에 %q가 없음", from)
		}
		return text
	}
	disabled := replaced("enabled: true", "enabled: false")
	inside := `id: %ID%
owner: platform-team
tier: core
enabled: true
kind: handler
entry: other-bot
triggers: [{source: schedule, name: daily, missed_run: skip, cron: "0 5 * * *", timezone: Asia/Seoul}]
models: []
tools: []
actions: []
output: {publish: none}
data_scope: internal
budget: {max_concurrency: 1, max_runs_per_day: 1, max_tokens_per_run: 0, timeout: 1m, max_cost_per_day: 0}
`
	for name, c := range map[string]struct {
		defs map[string]string
		bot  string
	}{
		"꺼진 봇":       {map[string]string{"review-bot": disabled}, ""},
		"꺼진 봇과 켜진 봇": {map[string]string{"old-bot": disabled, "review-bot": definition}, "review-bot"},
		"같은 워크플로를 쓰는 켜진 봇 둘": {map[string]string{"a-bot": definition, "review-bot": definition}, ""},
		"외부 봇이 아닌 정의와 함께":    {map[string]string{"other-bot": inside, "review-bot": definition}, "review-bot"},
		"읽지 못하는 정의":          {map[string]string{"review-bot": "id: review-bot\n"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := botsDir(t, c.defs)
			if _, invalid, err := botdef.Lint(dir); err != nil || (len(invalid) > 0) != (name == "읽지 못하는 정의") {
				t.Fatalf("정의 %v, %v", invalid, err)
			}
			authenticate, err := newAuthenticator(t.Context(), i.client, i.url, audience, dir, []string{caller})
			if err != nil {
				t.Fatal(err)
			}
			if bot, err := ask(authenticate, i.token(t, nil)); bot != c.bot || (err == nil) != (c.bot != "") {
				t.Errorf("봇 %q, 오류 %v", bot, err)
			}
			if c.bot == "" {
				return
			}
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if bot, err := ask(authenticate, i.token(t, nil)); bot != "" || err == nil {
				t.Errorf("정의를 지운 뒤: 봇 %q, 오류 %v", bot, err)
			}
		})
	}
}

func TestAuthenticator_UnreachableIssuer(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	client := server.Client()
	server.Close()
	if a, err := newAuthenticator(context.Background(), client, server.URL, audience, t.TempDir(), []string{caller}); err == nil || a != nil {
		t.Errorf("오류 %v, 기대값은 발급자 조회 실패", err)
	}
}
