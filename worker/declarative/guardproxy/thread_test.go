package guardproxy

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/ai-workkit/work-bot/route"
	"github.com/ai-workkit/work-bot/slackevent"
)

var _ route.ThreadReader = (*Threads)(nil)

const (
	threadTS    = "1700000000.000100"
	calledTS    = "1700000100.000200"
	slackToken  = "xoxb-FAKEFAKEFAKEFAKE"
	plainRoom   = `{"ok":true,"channel":{"id":"C0ROOM","is_im":false,"is_mpim":false,"is_ext_shared":false}}`
	threadReply = `{"type":"message","user":"U0OTHER","text":"text-marker","ts":"1700000200.000100","thread_ts":"1700000000.000100"}`
)

// 테스트 바이너리가 가짜 bot-guard도 된다. BOT_GUARD에 실제 실행 파일의 절대 경로를 넣으면 그것으로 돈다.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "proxy" {
		if len(os.Args) != 6 || os.Args[2] != "--config" || os.Args[4] != "--listen" {
			os.Exit(125) // 테스트를 실행하면 자기 자신을 되풀이해 띄운다
		}
		os.Exit(fakeGuard(os.Args[3], os.Args[5]))
	}
	os.Exit(m.Run())
}

// fakeGuard는 설정에 적힌 경로를 토큰과 함께 상류에 묻고 받은 글을 그대로 프록시의 응답으로 준다.
// 도구를 부르는 요청과 환경 변수도 상류에 헤더로 알린다.
func fakeGuard(configFile, socket string) int {
	var config struct {
		Upstreams map[string]struct {
			BaseURL   string `toml:"base_url"`
			TokenFile string `toml:"token_file"`
		} `toml:"upstreams"`
		Tools []struct{ Name, Path string } `toml:"tools"`
	}
	if _, err := toml.DecodeFile(configFile, &config); err != nil {
		panic(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		panic(err)
	}
	_, _ = fmt.Fprintln(os.Stderr, "bot-guard: proxy: listening "+socket)
	err = http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call, err := io.ReadAll(r.Body)
		if err != nil {
			panic(err)
		}
		token, err := os.ReadFile(config.Upstreams["slack"].TokenFile)
		if err != nil {
			panic(err)
		}
		req, err := http.NewRequest(http.MethodGet, config.Upstreams["slack"].BaseURL+config.Tools[0].Path, nil)
		if err != nil {
			panic(err)
		}
		req.Header.Set("Authorization", "Bearer "+string(token))
		req.Header.Set("X-Call", string(call))
		req.Header.Set("X-Env", fmt.Sprint(len(os.Environ())))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			panic(err)
		}
		w.WriteHeader(res.StatusCode)
		_, _ = io.Copy(w, res.Body)
	}))
	panic(err)
}

// threads는 answer로 답하는 가짜 상류를 읽는 Threads와 실행별 디렉터리의 상위를 돌려준다.
func threads(t *testing.T, guard string, answer http.HandlerFunc) (*Threads, string) {
	t.Helper()
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	dir, err := os.MkdirTemp("/tmp", "th") // t.TempDir()은 유닉스 소켓의 경로로 쓰기에 길다
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	token := filepath.Join(t.TempDir(), "slack-read-token")
	if err := os.WriteFile(token, []byte(slackToken), 0o400); err != nil {
		t.Fatal(err)
	}
	r, err := NewThreads(guard, token, dir)
	if err != nil {
		t.Fatal(err)
	}
	r.url = server.URL
	return r, dir
}

func self(t *testing.T) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func wantEmpty(t *testing.T, dir string) {
	t.Helper()
	if left, err := os.ReadDir(dir); err != nil || len(left) > 0 {
		t.Errorf("남은 것 %v, %v", left, err)
	}
}

// 가짜 bot-guard와 실제 bot-guard(BOT_GUARD)에서 같은 답이 나온다.
func TestThreads_ReadsOneThread(t *testing.T) {
	real := os.Getenv("BOT_GUARD") != ""
	var got []string
	r, dir := threads(t, cmp.Or(os.Getenv("BOT_GUARD"), self(t)), func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.RequestURI())
		if r.Header.Get("Authorization") != "Bearer "+slackToken {
			t.Error("프록시가 토큰 파일을 쓰지 않음")
		}
		switch {
		case r.URL.Path == "/api/conversations.info":
			_, _ = io.WriteString(w, plainRoom)
		case real:
			_, _ = io.WriteString(w, `{"ok":true,"messages":[`+threadReply+`],"has_more":false}`)
		default:
			if r.Header.Get("X-Call") != `{"tool":"thread_replies","args":{}}` || r.Header.Get("X-Env") != "0" {
				t.Errorf("도구 호출 %s, 환경 변수 %s개", r.Header.Get("X-Call"), r.Header.Get("X-Env"))
			}
			_, _ = io.WriteString(w, `{"ok":true,"body":"[{\"ts\":\"1700000200.000100\",\"user\":\"U0OTHER\"}]"}`)
		}
	})
	replies, err := r.RepliesAfter(t.Context(), "C0ROOM", threadTS, calledTS)
	if want := []slackevent.Message{{User: "U0OTHER", TS: "1700000200.000100"}}; err != nil || !slices.Equal(replies, want) {
		t.Errorf("답글 %+v, %v", replies, err)
	}
	if len(got) == 0 || !strings.HasPrefix(got[len(got)-1], "/api/conversations.replies?channel=C0ROOM&ts="+threadTS+"&oldest="+calledTS) {
		t.Errorf("상류가 받은 요청 %q", got)
	}
	wantEmpty(t, dir)
}

// 거부의 코드와 까닭이 오류에 남는다. 실제 bot-guard에는 Slack의 응답을, 가짜에는 그때 프록시가 주는 응답을 준다.
func TestThreads_Refusals(t *testing.T) {
	guard := os.Getenv("BOT_GUARD")
	for name, c := range map[string]struct{ room, replies, proxied, want string }{
		"바깥 조직과 함께 쓰는 방": {
			strings.Replace(plainRoom, `"is_ext_shared":false`, `"is_ext_shared":true`, 1), "",
			`{"ok":false,"error":{"code":"room_refused"}}`, "room_refused",
		},
		"Slack의 거부": {
			plainRoom, `{"ok":false,"error":"missing_scope"}`,
			`{"ok":false,"error":{"code":"upstream_refused","reason":"missing_scope"}}`, "upstream_refused missing_scope",
		},
		"다른 스레드의 글": {
			plainRoom, `{"ok":true,"messages":[` + strings.Replace(threadReply, threadTS, calledTS, 1) + `]}`,
			`{"ok":false,"error":{"code":"upstream_invalid"}}`, "upstream_invalid",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, dir := threads(t, cmp.Or(guard, self(t)), func(w http.ResponseWriter, r *http.Request) {
				switch {
				case guard == "":
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, c.proxied)
				case r.URL.Path == "/api/conversations.info":
					_, _ = io.WriteString(w, c.room)
				default:
					_, _ = io.WriteString(w, c.replies)
				}
			})
			replies, err := r.RepliesAfter(t.Context(), "C0ROOM", threadTS, calledTS)
			if refused := (*Error)(nil); replies != nil || !errors.As(err, &refused) || !strings.HasSuffix(err.Error(), ": "+c.want) {
				t.Errorf("답글 %v, 오류 %v", replies, err)
			}
			wantEmpty(t, dir)
		})
	}
}

// 읽지 못한 스레드를 답글이 없는 스레드로 돌려주면 사람이 답한 질문에 봇이 또 답한다.
func TestThreads_FailsInsteadOfEmpty(t *testing.T) {
	quoted := func(body string) string {
		data, err := jsontext.AppendQuote(nil, body)
		if err != nil {
			t.Fatal(err)
		}
		return `{"ok":true,"body":` + string(data) + `}`
	}
	for name, c := range map[string]struct {
		status       int
		answer, want string
	}{
		"Slack의 503": {502, `{"ok":false,"error":{"code":"upstream_status","status":503}}`, "upstream_status 503"},
		"너무 많은 답글":   {502, `{"ok":false,"error":{"code":"upstream_too_large"}}`, "upstream_too_large"},
		"빈 글":        {200, quoted(""), "모르는 모양"},
		"null":       {200, quoted("null"), "모르는 모양"},
		"모르는 필드":     {200, quoted(`[{"ts":"1700000200.000100","text":"text-marker"}]`), "모르는 모양"},
		"잘린 목록":      {200, `{"ok":true,"body":"[]","truncated":{"total_bytes":9}}`, "모르는 모양"},
	} {
		t.Run(name, func(t *testing.T) {
			r, dir := threads(t, self(t), func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.answer)
			})
			replies, err := r.RepliesAfter(t.Context(), "C0ROOM", threadTS, calledTS)
			if replies != nil || err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "marker") {
				t.Errorf("답글 %v, 오류 %v", replies, err)
			}
			wantEmpty(t, dir)
		})
	}
	r, dir := threads(t, self(t), func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, quoted("[]")) })
	if replies, err := r.RepliesAfter(t.Context(), "C0ROOM", threadTS, calledTS); err != nil || len(replies) != 0 {
		t.Errorf("답글이 없는 스레드: %v, %v", replies, err)
	}
	wantEmpty(t, dir)
}

// Retry-After가 길어도 실행의 시간 상한에서 끝나고 프록시와 파일이 남지 않는다.
func TestThreads_StopsWithContext(t *testing.T) {
	asked := make(chan struct{}, attempts)
	r, dir := threads(t, self(t), func(w http.ResponseWriter, _ *http.Request) {
		asked <- struct{}{}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"ok":false,"error":{"code":"rate_limited","retry_after_seconds":3600}}`)
	})
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-asked
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	if replies, err := r.RepliesAfter(ctx, "C0ROOM", threadTS, calledTS); replies != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("답글 %v, 오류 %v", replies, err)
	}
	wantEmpty(t, dir)
}

// 방과 시각은 설정의 경로에 글자로 들어간다. 경로의 뜻을 바꾸는 글자가 있으면 프록시를 띄우지 않는다.
func TestThreads_RejectsBeforeStart(t *testing.T) {
	r, dir := threads(t, "/없는/bot-guard", func(http.ResponseWriter, *http.Request) { t.Error("상류에 요청함") })
	for _, c := range [][3]string{
		{"D0DIRECT", threadTS, calledTS},
		{"", threadTS, calledTS},
		{"C0ROOM&channel=C0OTHER", threadTS, calledTS},
		{"{room}", threadTS, calledTS},
		{"C0ROOM\n", threadTS, calledTS},
		{"C0ROOM", "1700000000", calledTS},
		{"C0ROOM", threadTS, calledTS + "&limit=1"},
	} {
		if _, err := r.RepliesAfter(t.Context(), c[0], c[1], c[2]); err == nil || !strings.Contains(err.Error(), "읽을 수 있는 방이나 스레드가 아님") {
			t.Errorf("%q: %v", c, err)
		}
	}
	if _, err := r.RepliesAfter(t.Context(), "C0ROOM", threadTS, calledTS); err == nil {
		t.Error("없는 실행 파일로 띄움")
	}
	wantEmpty(t, dir)
	for _, c := range [][3]string{{"bot-guard", "/t", "/d"}, {"/g", "t", "/d"}, {"/g", "/t", "d"}} {
		if _, err := NewThreads(c[0], c[1], c[2]); err == nil {
			t.Errorf("상대 경로 %q를 받음", c)
		}
	}
}

// 설정에는 도구 하나와 글자로 적은 스레드만 있고 토큰의 값은 없다.
func TestThreads_Config(t *testing.T) {
	r, err := NewThreads("/bot-guard", "/run/slack-read-token", "/tmp")
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(r.config("C0ROOM", threadTS, calledTS), json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"limits":{"body_bytes":131072,"calls_per_minute":30},"tools":[{"args":{},"description":"부른 뒤에 달린 답글","name":"thread_replies",` +
		`"path":"/api/conversations.replies?channel=C0ROOM&ts=1700000000.000100&oldest=1700000100.000200","upstream":"slack"}],` +
		`"upstreams":{"slack":{"accept":"application/json","base_url":"https://slack.com","token_file":"/run/slack-read-token"}},"version":1}`
	if string(got) != want {
		t.Errorf("설정\n%s\n기대값\n%s", got, want)
	}
}
