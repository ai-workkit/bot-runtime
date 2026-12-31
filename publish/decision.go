package publish

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/publish/document"
)

// 제안의 상태. StatusPending과 StatusApproved만 바뀔 수 있다.
const (
	StatusPending  = "pending"
	StatusApproved = "approved"
	StatusRejected = "rejected"
	StatusExpired  = "expired"
	StatusExecuted = "executed"
	StatusFailed   = "failed"
	StatusRefused  = "refused"
)

var statuses = []string{StatusPending, StatusApproved, StatusRejected, StatusExpired, StatusExecuted, StatusFailed, StatusRefused}

// DecisionActivity가 돌려주는 ApplicationError의 종류. ErrTypeUndecided와 ErrTypeStatus만 다시 시도한다.
// 기다리는 동안 봇이 차단되면 budget.Blocked다.
const (
	ErrTypeUndecided     = "decision_pending"      // 아직 끝나지 않음. 기한이 지나면 오류 없이 끝나므로 실행의 오류로 나오지 않는다
	ErrTypeStatus        = "decision_unavailable"  // 온톨로지나 DB가 답하지 못함
	ErrTypeStatusRefused = "decision_refused"      // 모르는 제안이거나 온톨로지가 받지 않는 요청
	ErrTypeStatusAnswer  = "decision_answer"       // 답이 이 제안의 것이 아니거나 모르는 상태
	ErrTypeNoDocument    = "decision_document"     // 승인됐지만 승인 게이트가 문서를 내주지 않음
	ErrTypeNoOntology    = "decision_unconfigured" // 게시기에 온톨로지 설정이 없음
)

// 측정값이 아닌 설계 값이다.
const (
	statusTimeout = 10 * time.Second // 온톨로지는 1초 안에 답한다
	// lateness는 기한 전의 결정이나 실행 결과가 온톨로지에 늦게 도착하는 것을 기다리는 시간이다.
	lateness = 5 * time.Minute
	// outage는 그 뒤에도 게시기나 온톨로지가 답하지 않을 때 더 기다리는 시간이다.
	outage = 10 * time.Minute
)

// Waiting은 결정을 기다리는 제안 하나다.
type Waiting struct {
	BotID      string    `json:"bot_id"`
	ProposalID string    `json:"proposal_id"`
	ExpiresAt  time.Time `json:"expires_at"`
	// Document면 승인된 뒤 승인 문서까지 기다린다. 게시기가 실행하는 액션이다.
	Document bool `json:"document,omitempty"`
}

// Decision은 제안이 끝난 상태다. 기한이 지나도록 끝나지 않았으면 StatusPending이나 StatusApproved다.
type Decision struct {
	Status   string `json:"status"`
	Refusal  string `json:"refusal,omitempty"`  // 거부하거나 실패한 이유. 형식을 모르는 값은 비운다
	Executed bool   `json:"executed,omitempty"` // 실행기가 결과를 남겼다. 실패한 실행도 든다
	Document bool   `json:"document,omitempty"` // 승인 문서가 있다. ApprovedActivity가 제안 id로 읽는다
}

// AwaitDecision은 워크플로에서 제안이 끝나거나 기한이 지날 때까지 기다린다.
// 다시 읽기는 활동의 재시도라 서버가 세고 이력에 남지 않는다. 취소는 읽는 간격과 상관없이 바로 듣는다.
func AwaitDecision(ctx workflow.Context, w Waiting) (Decision, error) {
	left := max(w.ExpiresAt.Sub(workflow.Now(ctx)), 0)
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		TaskQueue:              TaskQueue,
		StartToCloseTimeout:    2 * statusTimeout,
		ScheduleToCloseTimeout: left + lateness + outage,
		RetryPolicy:            &temporal.RetryPolicy{InitialInterval: 5 * time.Second, BackoffCoefficient: 1.2, MaximumInterval: time.Minute},
	})
	var d Decision
	err := workflow.ExecuteActivity(ctx, DecisionActivity, w).Get(ctx, &d)
	return d, err
}

// Decisions는 온톨로지의 제안 상태 API다.
// 계약: ontology docs/design/proposals.md 「런타임이 읽는 상태」
type Decisions struct{ client *signedhttp.Client }

// NewDecisions는 온톨로지의 주소와 bot-runtime 키를 확인한다.
func NewDecisions(c signedhttp.Config) (*Decisions, error) {
	client, err := signedhttp.New(c, "bot-runtime", "v1/proposals")
	if err != nil {
		return nil, fmt.Errorf("publish: 온톨로지의 %w", err)
	}
	return &Decisions{client}, nil
}

// decide는 제안의 상태를 한 번 읽는다. 더 기다려야 하면 다시 시도할 오류다.
func (p *Publisher) decide(ctx context.Context, w Waiting) (Decision, error) {
	if p.Decisions == nil {
		return Decision{}, undecidable(ErrTypeNoOntology, "게시기에 온톨로지 설정이 없어 제안의 상태를 읽을 수 없음")
	}
	state, err := p.Decisions.status(ctx, w.ProposalID)
	got := state.Decision
	switch {
	case err != nil:
		return Decision{}, err
	case got.Status != StatusPending && got.Status != StatusApproved:
		return got, nil
	case time.Now().After(w.ExpiresAt.Add(lateness)): // 만료를 기록하는 쪽이 없어 상태만으로는 끝나지 않는다
		return got, nil
	case p.Blocked(ctx, w.BotID):
		return Decision{}, undecidable(budget.Blocked, "제안을 기다리는 동안 봇 %s이 차단됨", w.BotID)
	case w.Document && got.Status == StatusApproved:
		ready, err := p.document(ctx, w.ProposalID)
		if err != nil || ready {
			got.Document = ready
			return got, err
		}
	}
	return Decision{}, temporal.NewApplicationErrorWithOptions("제안이 아직 끝나지 않음: "+got.Status, ErrTypeUndecided,
		temporal.ApplicationErrorOptions{Category: temporal.ApplicationErrorCategoryBenign}) // 기다리는 것은 오류 로그와 지표에 남기지 않는다
}

// document는 승인 문서가 왔는지 본다. 없으면 관문에 부탁해 두고 다음에 다시 본다.
func (p *Publisher) document(ctx context.Context, proposalID string) (bool, error) {
	a, err := p.Documents.Read(ctx, proposalID)
	if errors.Is(err, document.ErrNotReady) {
		err = p.Documents.Request(ctx, proposalID)
	}
	switch {
	case err != nil:
		return false, temporal.NewApplicationErrorWithCause("승인 문서 확인", ErrTypeStatus, err)
	case a.Code != "":
		return false, undecidable(ErrTypeNoDocument, "승인된 제안 %s의 승인 문서를 받을 수 없음: %s", proposalID, a.Code)
	}
	return len(a.Envelope) > 0, nil
}

// refusalRE는 온톨로지의 거부 코드와 오류 코드의 형식이다.
var refusalRE = regexp.MustCompile(`^[a-z][a-z0-9_]*(:[a-z][a-z0-9_]*)?$`)

func undecidable(kind, format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), kind, nil)
}

// proposalState는 온톨로지가 답한 제안이다. 요청자를 주지 않는 온톨로지면 RequestedBy와 OnBehalfOf가 nil이다.
type proposalState struct {
	Decision
	RequestedBy *string // 제안한 봇(bot:<id>)
	OnBehalfOf  *string // 봇에게 요청한 사람(person:<id>). 없으면 빈 글자
}

// status는 지금 상태를 읽는다. 읽지 못하거나 모르는 값이면 오류다.
func (d *Decisions) status(ctx context.Context, id string) (proposalState, error) {
	if !proposalIDRE.MatchString(id) { // 요청 경로에 들어간다
		return proposalState{}, undecidable(ErrTypeStatusRefused, "제안 id의 형식이 틀림")
	}
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	code, data, err := d.client.At(id + "/status").Get(ctx)
	if err != nil {
		return proposalState{}, temporal.NewApplicationErrorWithCause("온톨로지 제안 상태 API 호출", ErrTypeStatus, err)
	}
	var answer struct {
		Code        string    `json:"code"`
		ProposalID  string    `json:"proposal_id"`
		Status      string    `json:"status"`
		Refusal     string    `json:"refusal"`
		RequestedBy *string   `json:"requested_by"`
		OnBehalfOf  *string   `json:"on_behalf_of"`
		Execution   *struct{} `json:"execution"`
	}
	unread := json.Unmarshal(data, &answer)
	if !refusalRE.MatchString(answer.Code) {
		answer.Code = "" // 모르는 형식의 값을 오류에 옮기지 않는다
	}
	switch {
	case code >= 500 || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout:
		return proposalState{}, temporal.NewApplicationError(fmt.Sprintf("온톨로지 제안 상태 API 응답 HTTP %d: code %q", code, answer.Code), ErrTypeStatus)
	case code != http.StatusOK:
		return proposalState{}, undecidable(ErrTypeStatusRefused, "온톨로지 제안 상태 API 응답 HTTP %d: code %q", code, answer.Code)
	case unread != nil || answer.ProposalID != id || !slices.Contains(statuses, answer.Status):
		return proposalState{}, undecidable(ErrTypeStatusAnswer, "제안 %s의 상태를 읽을 수 없음", id)
	}
	if !refusalRE.MatchString(answer.Refusal) {
		answer.Refusal = ""
	}
	return proposalState{
		Decision:    Decision{Status: answer.Status, Refusal: answer.Refusal, Executed: answer.Execution != nil},
		RequestedBy: answer.RequestedBy, OnBehalfOf: answer.OnBehalfOf,
	}, nil
}
