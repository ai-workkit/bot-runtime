package main

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ai-workkit/bot-runtime/codec"
	"github.com/ai-workkit/bot-runtime/netout"
)

func getenv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func file(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "value")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// settings는 외부 접속 없이 확인할 수 있는 설정이다.
func settings(t *testing.T) map[string]string {
	t.Helper()
	t.Setenv(netout.AllowEnv, "slack.com,api.github.com,hooks.slack.com")
	return map[string]string{
		botsDir:      "../../bots",
		settingsFile: file(t, `{}`),
		approvalKeys: file(t, `{"test-key":"11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo"}`),
		slackTokens:  "chat=" + file(t, "xoxb-chat\n") + ", notify=" + file(t, "xoxb-notify"),
		githubToken:  file(t, "github-token\n"),
	}
}

func TestRun_MissingSettings(t *testing.T) {
	err := run(t.Context(), getenv(nil), slog.New(slog.DiscardHandler), nil)
	for _, name := range []string{temporalAddress, temporalNamespace, codec.KeyringFileEnv, botsDir, settingsFile,
		databasePassword, slackTokens, githubToken, approvalKeys} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: 오류 %v", name, err)
		}
	}
}

func TestOffline(t *testing.T) {
	good := settings(t)
	p, _, err := offline(good)
	if err != nil {
		t.Fatal(err)
	}
	if p.Slack["chat"] == nil || p.Slack["notify"] == nil || len(p.Slack) != 2 || p.GitHub == nil || p.Verifier == nil {
		t.Errorf("%+v", p)
	}
	for name, change := range map[string]map[string]string{
		"앱 수준 토큰":   {slackTokens: "chat=" + file(t, "xapp-1")},
		"모르는 앱":     {slackTokens: "other=" + file(t, "xoxb-1")},
		"앱 이름 없음":   {slackTokens: file(t, "xoxb-1")},
		"같은 앱 두 번":  {slackTokens: good[slackTokens] + ",chat=" + file(t, "xoxb-1")},
		"빈 토큰":      {githubToken: file(t, " \n")},
		"없는 토큰 파일":  {githubToken: "/nonexistent"},
		"승인 키 없음":   {approvalKeys: file(t, `{}`)},
		"승인 키 형식":   {approvalKeys: file(t, `{"test-key":"짧음"}`)},
		"없는 정의":     {botsDir: "/nonexistent"},
		"설정의 모르는 키": {settingsFile: file(t, `{"unknown":1}`)},
	} {
		env := maps.Clone(good)
		maps.Copy(env, change)
		if _, _, err := offline(env); err == nil {
			t.Errorf("%s: 통과함", name)
		}
	}
	for _, allow := range []string{"slack.com", "slack.com,hooks.slack.com", "slack.com,api.github.com"} {
		t.Setenv(netout.AllowEnv, allow)
		if _, _, err := offline(good); err == nil {
			t.Errorf("허용 목록이 %s인데 통과함", allow)
		}
	}
}

func TestTokenFile_ReadsAgain(t *testing.T) {
	path := file(t, "xoxb-1")
	token, err := tokenFile(path, "xoxb-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("xoxb-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := token(); got != "xoxb-2" || err != nil {
		t.Errorf("%q %v", got, err)
	}
}

func TestSlackRoom(t *testing.T) {
	p, _, err := offline(settings(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		value, app string
		ok         bool
	}{
		{"", "approval", true},
		{"C0ROOM", "notify", true},
		{"G0ROOM", "notify", true},
		{"C0ROOM", "approval", false}, // 토큰이 없는 앱
		{"D0ROOM", "notify", false},   // 개인 메시지
		{"U0USER", "notify", false},
		{"#room", "notify", false},
	} {
		room, err := slackRoom(getenv(map[string]string{approvalRoom: c.value}), approvalRoom, p, c.app)
		if (err == nil) != c.ok || c.ok && room != c.value {
			t.Errorf("%q %s: %q %v", c.value, c.app, room, err)
		}
	}
}

// 하나라도 적었으면 주소와 키가 모두 맞아야 한다. 잘못 적은 채 뜨면 모든 답이 개인 메시지로 간다.
func TestOntology(t *testing.T) {
	key, bad, ca := file(t, strings.Repeat("0b", 32)), file(t, "짧은 키"), "../../netout/usage_test.go"
	const address = "https://ontology.example.com"
	for name, c := range map[string]struct {
		url, key, ca string
		rooms, ok    bool
	}{
		"모두 비움":      {"", "", "", false, true},
		"주소와 키":      {address, key, "", true, true},
		"루프백":        {"http://127.0.0.1:20080", key, "", true, true},
		"주소만":        {address, "", "", false, false},
		"키만":         {"", key, "", false, false},
		"CA만":        {"", "", ca, false, false},
		"평문 주소":      {"http://ontology.example.com", key, "", false, false},
		"형식이 다른 키":   {address, bad, "", false, false},
		"인증서가 없는 CA": {address, key, ca, false, false},
	} {
		rooms, err := ontology(getenv(map[string]string{ontologyURL: c.url, ontologyKeyFile: c.key, ontologyCAFile: c.ca}))
		if (rooms != nil) != c.rooms || (err == nil) != c.ok {
			t.Errorf("%s: %v %v", name, rooms, err)
		}
		if !c.ok {
			continue
		}
		// 같은 설정으로 제안의 상태를 읽는다
		if d, err := decisions(getenv(map[string]string{ontologyURL: c.url, ontologyKeyFile: c.key, ontologyCAFile: c.ca})); (d != nil) != c.rooms || err != nil {
			t.Errorf("%s: 제안의 상태 %v %v", name, d, err)
		}
	}
}

func TestExecutions(t *testing.T) {
	key := file(t, strings.Repeat("0f", 32)+"\n")
	const address, build = "https://ontology.example.com", "abc123"
	for name, c := range map[string]struct {
		url, key, build string
		used, ok        bool
	}{
		"키 없음":     {address, "", build, false, true},
		"모두 있음":    {address, key, build, true, true},
		"주소 없음":    {"", key, build, false, false},
		"빌드 id 없음": {address, key, "", false, false},
		"형식이 다른 키": {address, file(t, "0f"), build, false, false},
		"키 파일이 없음": {address, key + ".none", build, false, false},
	} {
		e, err := executions(getenv(map[string]string{ontologyURL: c.url, executionKeyFile: c.key, buildID: c.build}))
		if (e != nil) != c.used || (err == nil) != c.ok {
			t.Errorf("%s: %v %v", name, e, err)
		}
	}
}

// 하던 일은 멈추라는 신호를 받아도 끝낸다. 중간에 끊으면 올라간 알림을 보낸 것으로 적지 못해 다시 올린다.
func TestRepeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs strings.Builder
		var calls, finished int
		stop := repeat(time.Minute, slog.New(slog.NewTextHandler(&logs, nil)), "시험", func(ctx context.Context) error {
			calls++
			time.Sleep(10 * time.Second)
			if ctx.Err() == nil {
				finished++
			}
			return errors.New("못 보냄")
		})
		time.Sleep(125 * time.Second) // 0, 60, 120초에 시작하고 셋째는 아직 도는 중이다
		stop()
		if calls != 3 || finished != 3 || strings.Count(logs.String(), "시험 실패") != 3 || !strings.Contains(logs.String(), "못 보냄") {
			t.Errorf("부른 수 %d, 끝낸 수 %d, 로그 %s", calls, finished, logs.String())
		}
	})
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		stop := repeat(time.Hour, slog.New(slog.DiscardHandler), "시험", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
		synctest.Wait()
		stop()
		if waited := time.Since(start); waited != stopTimeout {
			t.Errorf("끝나지 않는 일을 %s 기다림", waited)
		}
	})
}
