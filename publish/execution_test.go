package publish

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-workkit/bot-approval/reqauth"
	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/runrecord"
)

// executionServer는 실행 결과를 받는 가짜 온톨로지다. answers를 차례로 주고 마지막은 되풀이한다.
type executionServer struct {
	*httptest.Server
	mu   sync.Mutex
	seen []map[string]any
}

func (s *executionServer) executions() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.seen...)
}

type executionAnswer struct {
	status int
	body   string
}

const requestKey = "0f"

// recordExecutions는 p가 올린 리뷰를 가짜 온톨로지에 남기게 한다.
func recordExecutions(t *testing.T, p *Publisher, answers ...executionAnswer) *executionServer {
	t.Helper()
	key, err := reqauth.ParseKey(strings.Repeat(requestKey, 32))
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := split(t, approved(t).Envelope)
	s := &executionServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if caller, err := reqauth.Verify(map[string][]reqauth.Key{"publisher": {key}}, r, data, time.Now()); err != nil || caller != "publisher" {
			t.Errorf("호출자 %q, 서명 확인 %v", caller, err)
		}
		if got := r.Method + " " + r.URL.Path; got != "POST /v1/proposals/"+doc.ProposalID+"/executions" {
			t.Errorf("요청 %s", got)
		}
		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			t.Error(err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		a := answers[min(len(s.seen), len(answers)-1)]
		s.seen = append(s.seen, body)
		w.WriteHeader(a.status)
		_, _ = io.WriteString(w, a.body)
	}))
	t.Cleanup(s.Close)
	if p.Executions, err = NewExecutions(signedhttp.Config{URL: s.URL, Key: key}, "abc123"); err != nil {
		t.Fatal(err)
	}
	return s
}

// 온톨로지의 external_ref가 올린 리뷰의 id다. dismiss_review_comment는 이 값으로 리뷰를 찾는다.
func TestExecutions_ReviewID(t *testing.T) {
	doc, _ := split(t, approved(t).Envelope)
	for name, c := range map[string]struct {
		github         *server
		result, reason string
		errType        string
	}{
		"올림":          {reviewServer(t), "succeeded", "readback_ok", ""},
		"다시 읽은 값이 다름": {mismatchServer(t), "failed", "readback_mismatch", ErrTypeReadback},
	} {
		t.Run(name, func(t *testing.T) {
			p := reviewPublisher(t, c.github)
			s := recordExecutions(t, p, executionAnswer{200, `{"status":"executed"}`})
			attrs, receipt, err := recordedRun(t, p, approved(t))
			var app *temporal.ApplicationError
			if c.errType == "" && (err != nil || receipt.Ref != "900") || c.errType != "" && (!errors.As(err, &app) || app.Type() != c.errType) {
				t.Fatalf("%+v %v", receipt, err)
			}
			at := float64(vectorNow)
			want := []map[string]any{{
				"nonce": doc.Nonce, "key_id": vectorKeyID, "executor_version": "abc123", "started_at": at, "finished_at": at,
				"result": c.result, "reason": c.reason, "external_ref": "900",
			}}
			if got := s.executions(); !reflect.DeepEqual(got, want) {
				t.Errorf("보낸 결과 %v\n기대값 %v", got, want)
			}
			if attrs[runrecord.ExternalRef] != "900" {
				t.Errorf("기록 %v", attrs)
			}
		})
	}
}

// 올리지 못했거나 확인하지 못한 게시는 결과를 보내지 않는다.
func TestExecutions_OnlySettled(t *testing.T) {
	refused := serve(t, func(w http.ResponseWriter, _ request) { answerGitHub(w, 422, `{}`) })
	unread := readServer(t, func(int, string) int { return http.StatusForbidden })
	for name, github := range map[string]*server{"올리지 못함": refused, "다시 읽지 못함": unread} {
		p := reviewPublisher(t, github)
		s := recordExecutions(t, p, executionAnswer{200, `{"status":"executed"}`})
		if _, _, err := recordedRun(t, p, approved(t)); err == nil {
			t.Errorf("%s: 성공으로 끝남", name)
		}
		if got := s.executions(); len(got) != 0 {
			t.Errorf("%s: 보낸 결과 %v", name, got)
		}
	}
}

// 남기지 못하면 리뷰를 다시 올리지 않고 결과만 다시 보낸다. 끝내 남기지 못하면 성공으로 끝내지 않는다.
func TestExecutions_Failures(t *testing.T) {
	attempts := int(Options().RetryPolicy.MaximumAttempts)
	down := executionAnswer{503, `{"code":"record_unavailable"}`}
	for name, c := range map[string]struct {
		answers []executionAnswer
		sent    int
		ok      bool
		code    string
	}{
		"다시 보내 남김":  {[]executionAnswer{down, {200, `{"status":"executed"}`}}, 2, true, ""},
		"계속 못 남김":   {[]executionAnswer{down}, attempts, false, "record_unavailable"},
		"다른 결과가 있음": {[]executionAnswer{{409, `{"code":"execution_conflict"}`}}, 1, false, "execution_conflict"},
		"모르는 문구":    {[]executionAnswer{{400, `{"code":"비밀 본문"}`}}, 1, false, "HTTP 400"},
		"리다이렉트":     {[]executionAnswer{{307, ``}}, 1, false, "HTTP 307"},
	} {
		t.Run(name, func(t *testing.T) {
			github := reviewServer(t)
			p := reviewPublisher(t, github)
			s := recordExecutions(t, p, c.answers...)
			attrs, _, err := recordedRun(t, p, approved(t))
			if n := len(github.posts()); n != 1 {
				t.Errorf("리뷰 %d개", n)
			}
			if got := len(s.executions()); got != c.sent {
				t.Errorf("%d번 보냄, 기대값 %d", got, c.sent)
			}
			if attrs[runrecord.ExternalRef] != "900" {
				t.Errorf("기록 %v", attrs)
			}
			if c.ok {
				if err != nil {
					t.Error(err)
				}
				return
			}
			var app *temporal.ApplicationError
			if !errors.As(err, &app) || app.Type() != ErrTypeUnrecorded || !strings.Contains(app.Message(), "리뷰 900") ||
				!strings.Contains(app.Message(), c.code) || strings.Contains(app.Message(), "비밀") {
				t.Errorf("%v", err)
			}
		})
	}
}

// 값이 다른 리뷰를 남기지 못했으면 다시 보낸 뒤에 원래 이유로 끝난다.
func TestExecutions_MismatchRetried(t *testing.T) {
	p := reviewPublisher(t, mismatchServer(t))
	s := recordExecutions(t, p, executionAnswer{503, `{}`}, executionAnswer{200, `{"status":"failed"}`})
	_, _, err := recordedRun(t, p, approved(t))
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || app.Type() != ErrTypeReadback || len(s.executions()) != 2 {
		t.Errorf("%v, %d번 보냄", err, len(s.executions()))
	}
}

func TestNewExecutions(t *testing.T) {
	key, err := reqauth.ParseKey(strings.Repeat(requestKey, 32))
	if err != nil {
		t.Fatal(err)
	}
	ok := signedhttp.Config{URL: "https://ontology.example.com", Key: key}
	for name, c := range map[string]struct {
		config  signedhttp.Config
		version string
	}{
		"버전 없음":     {ok, ""},
		"형식이 다른 버전": {ok, "빌드 1"},
		"평문 주소":     {signedhttp.Config{URL: "http://ontology.example.com", Key: key}, "abc123"},
		"키 없음":      {signedhttp.Config{URL: ok.URL}, "abc123"},
	} {
		if _, err := NewExecutions(c.config, c.version); err == nil {
			t.Errorf("%s: 받음", name)
		}
	}
	e, err := NewExecutions(ok, "abc123")
	if err != nil {
		t.Fatal(err)
	}
	// 제안 id는 요청 경로에 들어간다.
	for _, id := range []string{"", "../authz/room-check", "a/b", "a?b"} {
		if err := e.record(t.Context(), id, execution{}); err == nil || err.retry {
			t.Errorf("%q: %v", id, err)
		}
	}
}
