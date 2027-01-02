package publish

import (
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ai-workkit/bot-runtime/publish/reply"
)

const responseURL = "https://hooks.slack.com/actions/T0/1/secretresponse"

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func status(r *http.Request, code int, header http.Header) (*http.Response, error) {
	return &http.Response{Request: r, StatusCode: code, Header: header, Body: io.NopCloser(strings.NewReader("ok"))}, nil
}

func TestReplier(t *testing.T) {
	for _, c := range []struct {
		reply reply.Reply
		text  string
	}{
		{reply.Reply{Outcome: "recorded", Approvals: 1, Required: 2}, "승인을 기록함. 필요한 2명 가운데 1명이 승인함"},
		{reply.Reply{Outcome: "signed", Approvals: 2, Required: 2}, "승인됨. 승인 문서를 실행기에 넘김"},
		{reply.Reply{Outcome: "refused", Code: "self_approval"}, "반영하지 않음: 자기가 요청한 제안은 승인할 수 없음"},
		{reply.Reply{Outcome: "confirm"}, "반영하지 않음: 승인 전에 볼 근거를 이 버전은 보여 주지 못함"},
		{reply.Reply{Code: "unknown_user"}, "반영하지 않음: 승인 게이트에 등록되지 않은 사용자임"},
		{reply.Reply{}, "승인 게이트의 답을 받지 못함. 반영됐을 수 있음. 다시 누르면 결과를 알 수 있음"},
		// 모르는 값은 글에 옮기지 않는다.
		{reply.Reply{Outcome: "<!channel>", Code: "<https://example.com|확인>"}, "승인 게이트의 답을 읽지 못함. 반영되지 않았을 수 있음"},
	} {
		var requests int
		c.reply.URL = responseURL
		err := NewReplier(&http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			requests++
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if want := `{"response_type":"ephemeral","replace_original":false,"text":"` + c.text + `"}`; string(body) != want {
				t.Errorf("본문 %s, 기대값 %s", body, want)
			}
			if r.Method != http.MethodPost || r.URL.String() != responseURL || r.Header.Get("Authorization") != "" {
				t.Errorf("요청 %s %s, 헤더 %v", r.Method, r.URL, r.Header)
			}
			return status(r, 200, http.Header{})
		})}).Post(t.Context(), c.reply)
		if err != nil || requests != 1 {
			t.Errorf("%+v: 요청 %d번, 오류 %v", c.reply, requests, err)
		}
	}
}

func TestReplier_Failures(t *testing.T) {
	dropped := errors.New("연결이 끊김")
	for name, c := range map[string]struct {
		url    string
		answer transport
		retry  bool
		sent   int
	}{
		"Slack 밖의 주소": {"https://hooks.slack.com.example.com/actions/T0/1/secretresponse", nil, false, 0},
		"리다이렉트": {responseURL, func(r *http.Request) (*http.Response, error) {
			return status(r, 307, http.Header{"Location": {"https://example.com/"}})
		}, false, 1},
		"만료된 주소":     {responseURL, func(r *http.Request) (*http.Response, error) { return status(r, 404, http.Header{}) }, false, 1},
		"속도 제한":      {responseURL, func(r *http.Request) (*http.Response, error) { return status(r, 429, http.Header{}) }, true, 1},
		"결과를 모르는 실패": {responseURL, func(*http.Request) (*http.Response, error) { return nil, dropped }, false, 1},
	} {
		sent := 0
		err := NewReplier(&http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) { sent++; return c.answer(r) })}).
			Post(t.Context(), reply.Reply{URL: c.url})
		if err == nil || errors.Is(err, reply.ErrRetry) != c.retry || sent != c.sent {
			t.Errorf("%s: 요청 %d번, 오류 %v", name, sent, err)
		}
		if err != nil && strings.Contains(err.Error(), "secretresponse") {
			t.Errorf("%s: 오류에 주소가 들어감: %v", name, err)
		}
	}
}

var codeRE = regexp.MustCompile("`([a-z_]+)`")

// 고정한 bot-approval의 게이트 문서에 있는 답마다 글이 있다. bot-approval을 올릴 때 새 코드를 놓치지 않는다.
func TestButtonText_EveryCode(t *testing.T) {
	dir, err := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/ai-workkit/bot-approval").Output()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "docs", "gate-api.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n## POST /v1/interactions\n")
	section, _, _ = strings.Cut(section, "\n## ")
	answers := 0
	for line := range strings.Lines(section) {
		cells := strings.Split(line, "|")
		if len(cells) < 6 || !regexp.MustCompile(`^ [2-5]\d\d $`).MatchString(cells[1]) {
			continue
		}
		outcome := strings.Trim(cells[2], " `")
		codes := codeRE.FindAllStringSubmatch(cells[3], -1)
		if codes == nil {
			codes = [][]string{{"", ""}}
		}
		for _, code := range codes {
			answers++
			if textOf(reply.Reply{Outcome: outcome, Code: code[1]}) == badAnswer {
				t.Errorf("outcome %q, code %q의 글이 없음", outcome, code[1])
			}
		}
	}
	if answers != 27 { // 문서의 표를 읽지 못하면 위 검사가 비어 지나간다
		t.Errorf("문서에서 읽은 답 %d개", answers)
	}
}
