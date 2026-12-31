package publish

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-workkit/bot-approval/reqauth"
	"github.com/ai-workkit/bot-approval/signature"
	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/publish/document"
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

// 확인하지 못한 게시는 결과를 보내지 않는다.
func TestExecutions_OnlySettled(t *testing.T) {
	unread := readServer(t, func(int, string) int { return http.StatusForbidden })
	for name, github := range map[string]*server{"다시 읽지 못함": unread} {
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

// refusals는 서명을 확인한 뒤의 거부다. block은 거부하게 하고, 돌려준 함수는 그 까닭을 없앤다.
func refusals(t *testing.T) map[string]struct {
	block  func(p *Publisher, a *Approved) (lift func(p *Publisher, a *Approved))
	reason string
	kind   string
} {
	t.Helper()
	good := approved(t)
	text := signed(t, func(_ *signature.Payload, params map[string]string) { params["summary"] = "password=hunter2hunter2" })
	place := signed(t, func(doc *signature.Payload, params map[string]string) {
		doc.Target = "issue:1"
		params["pr"] = doc.Target
	})
	same := func(*Publisher, *Approved) {}
	return map[string]struct {
		block  func(p *Publisher, a *Approved) (lift func(p *Publisher, a *Approved))
		reason string
		kind   string
	}{
		"꺼진 봇": {func(p *Publisher, _ *Approved) func(*Publisher, *Approved) {
			on := p.Index
			p.Index = index(t, map[string]string{"review-bot": strings.Replace(actionsReviewBot, "[post_review_comment]", "[]", 1)})
			return func(p *Publisher, _ *Approved) { p.Index = on }
		}, "publish_bot", ErrTypeRejected},
		"회수된 권한": {func(p *Publisher, _ *Approved) func(*Publisher, *Approved) {
			allow := p.Allow
			p.Allow = func(context.Context, string, []string) error { return errors.New("회수됨") }
			return func(p *Publisher, _ *Approved) { p.Allow = allow }
		}, "publish_revoked", ErrTypeRejected},
		"바뀐 첨부": {func(_ *Publisher, a *Approved) func(*Publisher, *Approved) {
			a.Attachments = map[string][]byte{"comments.json": []byte("[ ]")}
			return func(_ *Publisher, a *Approved) { a.Attachments = good.Attachments }
		}, "publish_attachment", ErrTypeRejected},
		"부른 PR을 모르는 실행": {func(p *Publisher, _ *Approved) func(*Publisher, *Approved) {
			actions := p.Index
			p.Index = index(t, map[string]string{"review-bot": runtimeReviewBot})
			return func(p *Publisher, _ *Approved) { p.Index = actions }
		}, "publish_place", ErrTypeRejected},
		"PR이 아닌 대상": {func(_ *Publisher, a *Approved) func(*Publisher, *Approved) { a.Envelope = place; return same }, "publish_approval", ErrTypeRejected},
		"비밀값이 든 글":  {func(_ *Publisher, a *Approved) func(*Publisher, *Approved) { a.Envelope = text; return same }, "publish_secret", ErrTypeRejected},
		"GitHub의 거부": {func(p *Publisher, _ *Approved) func(*Publisher, *Approved) {
			ok := p.GitHub
			bad := *ok
			bad.url = serve(t, func(w http.ResponseWriter, _ request) { answerGitHub(w, 422, `{}`) }).URL
			p.GitHub = &bad
			return func(p *Publisher, _ *Approved) { p.GitHub = ok }
		}, "publish_refused", ErrTypeRefused},
	}
}

// 올라가지 않은 것이 확실한 거부는 실패로 남겨 그 PR의 다음 제안을 막지 않는다.
// 남긴 제안은 거부한 까닭이 없어져도 올라가지 않는다.
func TestExecutions_Refused(t *testing.T) {
	doc, _ := split(t, approved(t).Envelope)
	for name, c := range refusals(t) {
		t.Run(name, func(t *testing.T) {
			github := reviewServer(t)
			p := reviewPublisher(t, github)
			s := recordExecutions(t, p, executionAnswer{200, `{"status":"failed"}`})
			a := approved(t)
			lift := c.block(p, &a)
			at := float64(vectorNow)
			want := map[string]any{
				"nonce": doc.Nonce, "key_id": vectorKeyID, "executor_version": "abc123", "started_at": at, "finished_at": at,
				"result": "failed", "reason": c.reason, "external_ref": "",
			}
			for i := range 2 {
				attrs, _, err := recordedRun(t, p, a)
				kind := c.kind
				if i == 1 {
					kind = ErrTypeRejected
				}
				var app *temporal.ApplicationError
				if !errors.As(err, &app) || app.Type() != kind || !app.NonRetryable() || attrs[runrecord.ExternalRef] != nil {
					t.Errorf("%d번째: %v, 기록 %v", i+1, err, attrs)
				}
				if got := s.executions(); len(got) != i+1 || !reflect.DeepEqual(got[i], want) {
					t.Fatalf("%d번째: 보낸 결과 %v\n기대값 %v", i+1, got, want)
				}
				lift(p, &a)
			}
			if n := len(github.posts()); n != 0 {
				t.Errorf("실패로 남긴 제안의 리뷰 %d개", n)
			}
		})
	}
}

// 결과를 남기지 못해 다시 시도하는 사이 막은 까닭이 없어져도 올리지 않는다. 온톨로지가 이미 기록했을 수 있다.
func TestExecutions_RefusedRetried(t *testing.T) {
	attempts := int(Options().RetryPolicy.MaximumAttempts)
	down := executionAnswer{503, `{"code":"record_unavailable"}`}
	for name, c := range map[string]struct {
		answers []executionAnswer
		sent    int
		code    string // 끝내 남기지 못했으면 온톨로지의 코드
	}{
		"다시 보내 남김": {[]executionAnswer{down, {200, `{"status":"failed"}`}}, 2, ""},
		"계속 못 남김":  {[]executionAnswer{down}, attempts, "record_unavailable"},
		"끝난 제안":    {[]executionAnswer{{409, `{"code":"proposal_closed"}`}}, 1, "proposal_closed"},
	} {
		t.Run(name, func(t *testing.T) {
			github := reviewServer(t)
			p := reviewPublisher(t, github)
			s := recordExecutions(t, p, c.answers...)
			tries := 0
			p.Allow = func(context.Context, string, []string) error {
				if tries++; tries == 1 {
					return errors.New("회수됨")
				}
				return nil
			}
			_, _, err := recordedRun(t, p, approved(t))
			var app *temporal.ApplicationError
			if !errors.As(err, &app) || app.Type() != ErrTypeRejected || !strings.Contains(app.Message(), c.code) ||
				strings.Contains(app.Message(), "남기지 못함") != (c.code != "") {
				t.Errorf("%v", err)
			}
			got := s.executions()
			if len(got) != c.sent || got[len(got)-1]["reason"] != "publish_revoked" || len(github.posts()) != 0 {
				t.Errorf("보낸 결과 %v, 리뷰 %d개", got, len(github.posts()))
			}
		})
	}
}

// 올라갔는지 모르거나 다시 시도할 실패, 남의 승인 문서, 이미 올린 리뷰는 실패로 남기지 않는다.
func TestExecutions_NotRefused(t *testing.T) {
	answering := func(status int) *server {
		return serve(t, func(w http.ResponseWriter, _ request) { answerGitHub(w, status, `{}`) })
	}
	revoke := func(p *Publisher) {
		p.Allow = func(context.Context, string, []string) error { return errors.New("회수됨") }
	}
	post := func(p *Publisher, a Approved) {
		executions := p.Executions
		p.Executions = nil
		if _, err := p.PublishApproved(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		p.Executions = executions
	}
	other := approved(t)
	other.Envelope = signed(t, func(doc *signature.Payload, _ map[string]string) { doc.ProposalID += "x" })
	for name, c := range map[string]struct {
		github *server
		change func(p *Publisher, a *Approved)
		kind   string
	}{
		"올라갔는지 모름": {answering(502), nil, ErrTypeUnknown},
		"속도 제한":    {answering(429), nil, ErrTypeNotSent},
		"보내다 멈춘 뒤 권한 회수": {reviewServer(t), func(p *Publisher, a *Approved) {
			doc, _ := split(t, a.Envelope)
			if _, _, err := p.Once.Claim(t.Context(), claim{"proposal:" + doc.ProposalID, doc.Nonce, a.BotID}); err != nil {
				t.Fatal(err)
			}
			revoke(p)
		}, ErrTypeRejected},
		"올린 뒤 권한 회수":  {reviewServer(t), func(p *Publisher, a *Approved) { post(p, *a); revoke(p) }, ErrTypeRejected},
		"다른 제안이 쓴 문서": {reviewServer(t), func(p *Publisher, _ *Approved) { post(p, other) }, ErrTypeRejected},
		"틀린 서명":       {reviewServer(t), func(_ *Publisher, a *Approved) { a.Envelope = []byte("{}") }, ErrTypeRejected},
		"문서와 다른 제안": {reviewServer(t), func(p *Publisher, a *Approved) {
			p.Documents = &fakeDocuments{answers: map[string]document.Answer{"p-other": {Envelope: a.Envelope}}}
			a.Envelope, a.ProposalID = nil, "p-other"
		}, ErrTypeRejected},
		"막지 못한 게시 기록": {reviewServer(t), func(p *Publisher, _ *Approved) { p.Once.(*memory).lost = errors.New("DB 끊김"); revoke(p) }, ErrTypeRejected},
	} {
		t.Run(name, func(t *testing.T) {
			p := reviewPublisher(t, c.github)
			s := recordExecutions(t, p, executionAnswer{200, `{}`})
			a := approved(t)
			if c.change != nil {
				c.change(p, &a)
			}
			_, _, err := recordedRun(t, p, a)
			var app *temporal.ApplicationError
			if !errors.As(err, &app) || app.Type() != c.kind {
				t.Errorf("%v, 기대값 %s", err, c.kind)
			}
			if got := s.executions(); len(got) != 0 {
				t.Errorf("보낸 결과 %v", got)
			}
		})
	}
}

// 거부된 게시의 자리를 돌려놓지 못하면 올라갔는지 모르는 게시로 본다.
func TestRefusalOf_Unknown(t *testing.T) {
	refused := &sendError{err: errors.New("422")}
	if got := refusalOf(fmt.Errorf("%w: %w", errUnknown, refused)); got != "" {
		t.Errorf("이유 %q", got)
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
