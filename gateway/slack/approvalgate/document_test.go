package approvalgate

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/bot-approval/reqauth"
	"github.com/ai-workkit/bot-approval/signature"

	"github.com/ai-workkit/bot-runtime/publish/document"
)

// 문서는 바이트 그대로 넘기고, 다시 읽어도 나오지 않는 응답만 끝난 것으로 본다. 오류에 응답의 내용이 없다.
func TestDocuments_Fetch(t *testing.T) {
	key, err := reqauth.ParseKey(strings.Repeat("0b", 32))
	if err != nil {
		t.Fatal(err)
	}
	const envelope = `{"v":2, "sig":"비밀"}`
	for name, c := range map[string]struct {
		status   int
		body     string
		want     document.Answer
		notReady bool
	}{
		"문서":        {200, envelope, document.Answer{Envelope: []byte(envelope)}, false},
		"서명 전":      {409, `{"code":"not_signed"}`, document.Answer{}, true},
		"모르는 제안":    {404, `{"code":"unknown_proposal"}`, document.Answer{Code: "unknown_proposal"}, false},
		"내줄 문서가 없음": {404, `{"code":"no_envelope"}`, document.Answer{Code: "no_envelope"}, false},
		"기한이 지남":    {410, `{"code":"expired"}`, document.Answer{Code: "expired"}, false},
		"id 형식":     {400, `{"code":"bad_request"}`, document.Answer{Code: "bad_request"}, false},
		"API가 꺼짐":   {404, "404 page not found", document.Answer{}, false},
		"DB 오류":     {503, `{"code":"store_unavailable"}`, document.Answer{}, false},
		"다른 상태의 코드": {403, `{"code":"expired"}`, document.Answer{}, false},
		"빈 문서":      {200, "", document.Answer{}, false},
		"상한을 넘은 문서": {200, "비밀" + strings.Repeat("a", signature.MaxEnvelopeBytes), document.Answer{}, false},
		"리다이렉트":     {307, "", document.Answer{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				caller, denied := reqauth.Verify(map[string][]reqauth.Key{"runtime": {key}}, r, data, time.Now())
				if got := r.Method + " " + r.URL.Path; err != nil || denied != nil || caller != "runtime" || len(data) != 0 || got != "GET /v1/approvals/p-1/envelope" {
					t.Errorf("요청 %s, 호출자 %q, 본문 %d바이트, %v %v", got, caller, len(data), err, denied)
				}
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			}))
			defer server.Close()
			d, err := NewDocuments(Config{URL: server.URL, Key: key})
			if err != nil {
				t.Fatal(err)
			}
			got, err := d.Fetch(t.Context(), "p-1")
			if string(got.Envelope) != string(c.want.Envelope) || got.Code != c.want.Code {
				t.Errorf("%+v", got)
			}
			decided := len(c.want.Envelope) > 0 || c.want.Code != ""
			if (err == nil) != decided || errors.Is(err, document.ErrNotReady) != c.notReady || err != nil && strings.Contains(err.Error(), "비밀") {
				t.Errorf("오류 %v", err)
			}
		})
	}
	if _, err := NewDocuments(Config{URL: "http://approval.example.com", Key: key}); err == nil {
		t.Error("평문 주소를 받음")
	}
}
