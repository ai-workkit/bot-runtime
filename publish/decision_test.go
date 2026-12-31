package publish

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/bot-approval/reqauth"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
)

// decisions는 제안 p-1의 상태를 물으면 status와 body로 답하는 가짜 온톨로지를 읽는다.
func decisions(t *testing.T, status int, body string) *Decisions {
	t.Helper()
	return decisionsOf(t, "p-1", status, body)
}

func decisionsOf(t *testing.T, id string, status int, body string) *Decisions {
	t.Helper()
	key, err := reqauth.ParseKey(strings.Repeat("0b", 32))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		caller, denied := reqauth.Verify(map[string][]reqauth.Key{"bot-runtime": {key}}, r, data, time.Now())
		if got := r.Method + " " + r.URL.Path; err != nil || denied != nil || caller != "bot-runtime" || len(data) != 0 || got != "GET /v1/proposals/"+id+"/status" {
			t.Errorf("요청 %s, 호출자 %q, 본문 %d바이트, %v %v", got, caller, len(data), err, denied)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	d, err := NewDecisions(signedhttp.Config{URL: server.URL, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// decideOnce는 활동을 한 번 부른다. d는 nil일 수 있다.
func decideOnce(t *testing.T, d *Decisions, w Waiting) (Decision, error) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	blocked := func(_ context.Context, botID string) bool { return botID == "stopped" }
	(&Publisher{Decisions: d, Blocked: blocked}).Register(env)
	got, err := env.ExecuteActivity(DecisionActivity, w)
	if err != nil {
		return Decision{}, err
	}
	var decision Decision
	if err := got.Get(&decision); err != nil {
		t.Fatal(err)
	}
	return decision, nil
}

// 바뀔 수 있는 상태는 기한이 지날 때까지 다시 읽는다. 승인만으로는 끝나지 않는다.
func TestDecisions_Status(t *testing.T) {
	now := time.Now()
	open, late, over := now.Add(time.Hour), now.Add(-lateness/2), now.Add(-2*lateness)
	for name, c := range map[string]struct {
		body string
		at   time.Time
		want Decision // 비어 있으면 다시 읽는다
	}{
		"기다림":           {`"status":"pending"`, open, Decision{}},
		"승인":            {`"status":"approved"`, open, Decision{}},
		"기한 직후의 승인":     {`"status":"approved"`, late, Decision{}},
		"기한이 지난 승인":     {`"status":"approved"`, over, Decision{Status: StatusApproved}},
		"기한이 지난 기다림":    {`"status":"pending"`, over, Decision{Status: StatusPending}},
		"거절":            {`"status":"rejected"`, open, Decision{Status: StatusRejected}},
		"만료":            {`"status":"expired"`, open, Decision{Status: StatusExpired}},
		"거부":            {`"status":"refused","refusal":"limit:per_day"`, open, Decision{Status: StatusRefused, Refusal: "limit:per_day"}},
		"실행됨":           {`"status":"executed","execution":{"result":"succeeded"}`, open, Decision{Status: StatusExecuted, Executed: true}},
		"실행 실패":         {`"status":"failed","execution":{"result":"failed"}`, open, Decision{Status: StatusFailed, Executed: true}},
		"형식을 모르는 거부 코드": {`"status":"refused","refusal":"비밀 본문"`, open, Decision{Status: StatusRefused}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := decideOnce(t, decisions(t, http.StatusOK, `{"proposal_id":"p-1",`+c.body+`}`), Waiting{ProposalID: "p-1", ExpiresAt: c.at})
			if c.want != (Decision{}) {
				if err != nil || got != c.want {
					t.Errorf("%+v, %v", got, err)
				}
				return
			}
			app := appError(err)
			if app == nil || app.Type() != ErrTypeUndecided || app.NonRetryable() || app.Category() != temporal.ApplicationErrorCategoryBenign {
				t.Errorf("%+v, %v", got, err)
			}
		})
	}
}

// 기다리는 중의 차단을 듣는다. 이미 끝난 제안의 결과는 버리지 않는다.
func TestDecisions_Blocked(t *testing.T) {
	w := Waiting{BotID: "stopped", ProposalID: "p-1", ExpiresAt: time.Now().Add(time.Hour)}
	for _, status := range []string{StatusPending, StatusApproved} {
		_, err := decideOnce(t, decisions(t, 200, `{"proposal_id":"p-1","status":"`+status+`"}`), w)
		if app := appError(err); app == nil || app.Type() != budget.Blocked || !app.NonRetryable() {
			t.Errorf("%s: %v", status, err)
		}
	}
	if got, err := decideOnce(t, decisions(t, 200, `{"proposal_id":"p-1","status":"executed"}`), w); err != nil || got.Status != StatusExecuted {
		t.Errorf("%+v, %v", got, err)
	}
}

// 읽지 못한 답과 모르는 값은 어느 상태로도 보지 않는다.
func TestDecisions_Failures(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
		kind   string
		retry  bool
	}{
		"모르는 제안":      {404, `{"code":"unknown_proposal"}`, ErrTypeStatusRefused, false},
		"다른 호출자":      {403, `{"code":"wrong_caller"}`, ErrTypeStatusRefused, false},
		"리다이렉트":       {307, ``, ErrTypeStatusRefused, false},
		"읽을 수 없음":     {503, `{"code":"proposal_unavailable"}`, ErrTypeStatus, true},
		"너무 많음":       {429, ``, ErrTypeStatus, true},
		"모르는 상태":      {200, `{"proposal_id":"p-1","status":"비밀 본문"}`, ErrTypeStatusAnswer, false},
		"상태 없음":       {200, `{"proposal_id":"p-1"}`, ErrTypeStatusAnswer, false},
		"다른 제안의 답":    {200, `{"proposal_id":"p-2","status":"executed"}`, ErrTypeStatusAnswer, false},
		"JSON이 아님":    {200, `executed`, ErrTypeStatusAnswer, false},
		"모르는 코드의 404": {404, `{"code":"비밀 본문"}`, ErrTypeStatusRefused, false},
	} {
		t.Run(name, func(t *testing.T) {
			// 기한이 지났어도 읽지 못한 것은 끝난 상태가 아니다
			got, err := decideOnce(t, decisions(t, c.status, c.body), Waiting{ProposalID: "p-1", ExpiresAt: time.Now().Add(-time.Hour)})
			app := appError(err)
			if app == nil || app.Type() != c.kind || app.NonRetryable() == c.retry || strings.Contains(err.Error(), "비밀") {
				t.Errorf("%+v, %v", got, err)
			}
		})
	}

	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	key, err := reqauth.ParseKey(strings.Repeat("0b", 32))
	if err != nil {
		t.Fatal(err)
	}
	closed, err := NewDecisions(signedhttp.Config{URL: server.URL, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decideOnce(t, closed, Waiting{ProposalID: "p-1"}); appError(err) == nil || appError(err).Type() != ErrTypeStatus || appError(err).NonRetryable() {
		t.Errorf("연결 실패: %v", err)
	}
	if _, err := decideOnce(t, nil, Waiting{ProposalID: "p-1"}); appError(err) == nil || appError(err).Type() != ErrTypeNoOntology || !appError(err).NonRetryable() {
		t.Errorf("설정 없음: %v", err)
	}
	for _, id := range []string{"", "../authz/room-check", "a/b", "a?b"} { // 요청 경로에 들어간다
		if _, err := decideOnce(t, closed, Waiting{ProposalID: id}); appError(err) == nil || appError(err).Type() != ErrTypeStatusRefused {
			t.Errorf("%q: %v", id, err)
		}
	}
	if _, err := NewDecisions(signedhttp.Config{URL: "http://ontology.example.com", Key: key}); err == nil {
		t.Error("평문 주소를 받음")
	}
}

// appError는 err의 ApplicationError다. 없으면 nil이다.
func appError(err error) *temporal.ApplicationError {
	app, _ := errors.AsType[*temporal.ApplicationError](err)
	return app
}
