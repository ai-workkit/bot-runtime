// Package propose는 실행이 낸 변경 제안을 온톨로지 제안 API에 낸다. 활동은 디스패처에서만 돈다.
// 계약은 docs/design/tasks/rt-propose.md.
package propose

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/ai-workkit/bot-approval/card"
	"github.com/ai-workkit/bot-approval/signature"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/internal/runtask"
	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/wltoken"
)

// Activity는 제안 하나를 내는 활동의 이름이다. 인자는 handler.ProposedAction, 결과는 Receipt다.
const Activity = "propose.submit"

// 활동이 돌려주는 ApplicationError의 종류. ErrTypeVersion과 ErrTypeUnavailable만 다시 시도한다.
const (
	ErrTypeUnconfigured = "proposal_unconfigured" // 디스패처에 온톨로지 주소가 없음
	ErrTypeRun          = "proposal_run"          // 디스패처가 시작한 실행이 아니거나 작업을 읽을 수 없음
	ErrTypeVersion      = "proposal_version"      // 디스패처가 읽은 정의에 없는 봇이나 버전
	ErrTypeTimeout      = "proposal_timeout"      // 실행의 시간이 끝나 토큰을 만들 수 없음
	ErrTypeRequest      = "proposal_request"      // 온톨로지가 다시 보내도 받지 않을 요청
	ErrTypeUnavailable  = "proposal_unavailable"  // 응답이 없거나 접수하지 못함
	ErrTypeAnswer       = "proposal_answer"       // 접수됐지만 응답이 보낸 제안과 맞지 않음
)

// 온톨로지에 보내지 않고 거부한 이유. 온톨로지의 거부 코드와 함께 Receipt.Refusal에 들어간다.
const (
	RefusalAction  = "action_not_declared" // 정의의 actions에 없는 액션
	RefusalRevoked = "approval_revoked"    // 무승인 권한을 회수한 봇의 정책 승인 액션
)

// Receipt.Status의 값. StatusRefused 말고는 온톨로지가 주는 상태다.
const (
	StatusPending  = publish.StatusPending
	StatusApproved = publish.StatusApproved
	StatusRejected = publish.StatusRejected
	StatusExpired  = publish.StatusExpired
	StatusExecuted = publish.StatusExecuted
	StatusFailed   = publish.StatusFailed
	StatusRefused  = publish.StatusRefused
)

var statuses = []string{StatusPending, StatusApproved, StatusRejected, StatusExpired, StatusExecuted, StatusFailed}

// 측정값이 아닌 설계 값이다.
const (
	// attemptTimeout은 온톨로지가 제안 하나를 처리하는 상한 20초에 기록을 읽는 시간을 더한 값이다.
	attemptTimeout = 30 * time.Second
	readTimeout    = 5 * time.Second
)

// Receipt는 제안 하나의 결과다. Status가 pending이면 Card가 있고 refused면 Refusal이 있다.
type Receipt struct {
	ProposalID string                `json:"proposal_id,omitempty"` // 온톨로지에 보내지 않고 거부했으면 비어 있다
	Status     string                `json:"status"`
	Refusal    string                `json:"refusal,omitempty"`
	ExpiresAt  time.Time             `json:"expires_at,omitzero"`
	Card       *publish.ApprovalCard `json:"card,omitempty"` // publish.card의 인자 그대로
}

// Submit은 워크플로에서 제안 하나를 낸다. 다시 시도해도 온톨로지에는 제안이 하나다.
func Submit(ctx workflow.Context, t task.Task, p handler.ProposedAction) (Receipt, error) {
	left := t.Deadline.Sub(workflow.Now(ctx))
	if left <= 0 {
		return Receipt{}, fail(ErrTypeTimeout, "제안을 내기 전에 deadline이 지남")
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		TaskQueue:           schedule.TaskQueue,
		StartToCloseTimeout: attemptTimeout,
		// 토큰은 부른 때부터 정의의 timeout까지만 만들 수 있다.
		ScheduleToCloseTimeout: min(left, time.Duration(t.Budget.TimeoutSeconds)*time.Second) + attemptTimeout,
		RetryPolicy:            &temporal.RetryPolicy{MaximumInterval: 30 * time.Second},
		// 활동에는 취소가 닿지 않는다. 기다리지 않으면 접수된 제안의 id가 실행 기록에 남지 않는다.
		WaitForCancellation: true,
	})
	var r Receipt
	err := workflow.ExecuteActivity(ctx, Activity, p).Get(ctx, &r)
	return r, err
}

// Config는 Submitter에 필요한 값이다. 모든 필드가 필수다.
type Config struct {
	Ontology signedhttp.Config // Key는 쓰지 않는다. 봇의 토큰으로 인증한다
	Signer   *wltoken.Signer
	History  runtask.History                                                   // client.Client
	Payloads converter.DataConverter                                           // 실행 기록을 읽을 변환기. (*codec.Codec).DataConverter
	Index    func() *dispatch.Index                                            // 부를 때마다 지금 정의를 준다
	Approval func(ctx context.Context, botID string, approvers []string) error // (*dispatch.Blocks).CheckApproval
}

// Submitter는 제안을 내는 활동이다. 영값의 활동은 ErrTypeUnconfigured로 끝난다.
type Submitter struct {
	config   Config
	ontology *signedhttp.Endpoint
	policy   map[string]bool // 사람 승인 없이 실행되는 액션
}

// New는 온톨로지의 주소를 확인한다.
func New(c Config) (*Submitter, error) {
	endpoint, err := signedhttp.NewEndpoint(c.Ontology, "v1/proposals")
	if err != nil {
		return nil, fmt.Errorf("propose: 온톨로지의 %w", err)
	}
	policy, err := publish.PolicyActions()
	if err != nil {
		return nil, err
	}
	return &Submitter{c, endpoint, policy}, nil
}

// Register는 활동을 schedule.TaskQueue의 워커에 등록한다.
func (s *Submitter) Register(r worker.ActivityRegistry) {
	r.RegisterActivityWithOptions(func(ctx context.Context, p handler.ProposedAction) (Receipt, error) {
		return s.submit(ctx, activity.GetInfo(ctx), p)
	}, activity.RegisterOptions{Name: Activity})
}

// submit은 봇, 버전, 요청자, trace를 실행 기록에서 읽는다. 인자에는 제안의 내용만 있어 워커가 다른 봇이나 사람을 고를 수 없다.
func (s *Submitter) submit(ctx context.Context, info activity.Info, p handler.ProposedAction) (Receipt, error) {
	if s.ontology == nil {
		return Receipt{}, fail(ErrTypeUnconfigured, "디스패처에 온톨로지 제안 API의 설정이 없음")
	}
	reading, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	t, err := s.taskOf(reading, info.WorkflowExecution)
	if err != nil {
		return Receipt{}, err
	}
	index := s.config.Index()
	bot := index.Bot(t.BotID)
	if bot == nil || index.Version(t.BotID) != t.BotVersion { // 배포 중에는 다른 레플리카가 이 버전을 읽었을 수 있다
		return Receipt{}, temporal.NewApplicationError(fmt.Sprintf("디스패처의 정의에 없음: %s@%s", t.BotID, t.BotVersion), ErrTypeVersion)
	}
	if !slices.Contains(bot.Actions, p.Action) {
		return Receipt{Status: StatusRefused, Refusal: RefusalAction}, nil
	}
	if s.policy[p.Action] {
		if err := s.config.Approval(ctx, t.BotID, nil); err != nil {
			return Receipt{Status: StatusRefused, Refusal: RefusalRevoked}, nil //nolint:nilerr // 거부는 결과로 남긴다
		}
	}
	now := time.Now()
	token, err := s.config.Signer.Mint(wltoken.Request{
		Task: t, Bot: bot, Version: t.BotVersion, Scope: wltoken.ScopePropose,
		// 자리를 기다린 시간은 실행의 timeout에 들지 않는다. 서버의 시계가 앞설 수 있다.
		StartedAt: earlier(info.ScheduledTime, now),
	}, now)
	switch {
	case errors.Is(err, wltoken.ErrRunOver):
		return Receipt{}, fail(ErrTypeTimeout, "실행의 시간이 끝나 제안을 낼 수 없음")
	case err != nil:
		return Receipt{}, fail(ErrTypeRun, "토큰을 만들 수 없음: %v", err)
	}
	return s.send(ctx, t, p, token)
}

func (s *Submitter) taskOf(ctx context.Context, run workflow.Execution) (task.Task, error) {
	t, err := runtask.Reader{History: s.config.History, Payloads: s.config.Payloads}.Task(ctx, run)
	if refused, ok := errors.AsType[*runtask.RefusedError](err); ok {
		return task.Task{}, fail(ErrTypeRun, "%s", refused.Reason)
	}
	if err != nil {
		return task.Task{}, fmt.Errorf("propose: %w", err)
	}
	return t, nil
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

var (
	proposalID  = regexp.MustCompile(`^p-[0-9a-f]{32}$`)
	refusalCode = regexp.MustCompile(`^[a-z][a-z0-9_]*(:[a-z][a-z0-9_]*)?$`)
)

// send는 제안을 보내고 응답을 읽는다. 온톨로지가 제안 ID를 내용의 해시로 정해 같은 실행이 다시 보내도 제안은 하나다.
// 오류에는 응답의 코드만 적는다. 이유 문구에는 파라미터의 값이 들어 있을 수 있다.
func (s *Submitter) send(ctx context.Context, t task.Task, p handler.ProposedAction, token wltoken.Token) (Receipt, error) {
	body, err := json.Marshal(p)
	if err != nil {
		return Receipt{}, fail(ErrTypeRequest, "제안을 JSON으로 쓸 수 없음")
	}
	status, data, err := s.ontology.Post(ctx, body, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token.Compact())
		r.Header.Set("traceparent", t.TraceParent)
	})
	if err != nil {
		return Receipt{}, temporal.NewApplicationErrorWithCause("온톨로지 제안 API 호출", ErrTypeUnavailable, err)
	}
	var answer struct {
		Code       string         `json:"code"`
		ProposalID string         `json:"proposal_id"`
		Status     string         `json:"status"`
		Refusal    string         `json:"refusal"`
		ExpiresAt  int64          `json:"expires_at"`
		Card       string         `json:"card_sha256"`
		Message    jsontext.Value `json:"message"`
	}
	unread := json.Unmarshal(data, &answer)
	if !refusalCode.MatchString(answer.Code) {
		answer.Code = "" // 모르는 형식의 값을 오류에 옮기지 않는다
	}
	switch {
	case status == http.StatusOK || status == http.StatusUnprocessableEntity && answer.Code == "proposal_refused":
	case status >= 500 || status == http.StatusTooManyRequests || status == http.StatusRequestTimeout:
		return Receipt{}, temporal.NewApplicationError(fmt.Sprintf("온톨로지 제안 API 응답 HTTP %d: code %q", status, answer.Code), ErrTypeUnavailable)
	default:
		return Receipt{}, fail(ErrTypeRequest, "온톨로지 제안 API 응답 HTTP %d: code %q", status, answer.Code)
	}
	if unread != nil || !proposalID.MatchString(answer.ProposalID) {
		return Receipt{}, fail(ErrTypeAnswer, "온톨로지 제안 API의 HTTP %d 응답을 읽을 수 없음", status)
	}
	if status != http.StatusOK {
		if !refusalCode.MatchString(answer.Refusal) {
			return Receipt{}, fail(ErrTypeAnswer, "제안 %s의 거부 코드를 읽을 수 없음", answer.ProposalID)
		}
		return Receipt{ProposalID: answer.ProposalID, Status: StatusRefused, Refusal: answer.Refusal}, nil
	}
	if !slices.Contains(statuses, answer.Status) {
		return Receipt{}, fail(ErrTypeAnswer, "제안 %s의 상태를 읽을 수 없음", answer.ProposalID)
	}
	r := Receipt{ProposalID: answer.ProposalID, Status: answer.Status, ExpiresAt: time.Unix(answer.ExpiresAt, 0).UTC()}
	if r.Status != StatusPending {
		return r, nil // 다시 보낸 사이에 결정됐다. 응답에 카드가 없다
	}
	r.Card, err = cardOf(t, p, answer.ProposalID, answer.Card, answer.Message)
	if err != nil {
		return Receipt{}, fail(ErrTypeAnswer, "제안 %s의 카드: %v", answer.ProposalID, err)
	}
	return r, nil
}

// cardOf는 게시기에 넘길 값을 만든다. 카드의 해시가 보낸 제안의 것과 다르면 오류다.
func cardOf(t task.Task, p handler.ProposedAction, id, sum string, message jsontext.Value) (*publish.ApprovalCard, error) {
	params, err := json.Marshal(p.Params)
	if err != nil {
		return nil, err
	}
	c := publish.ApprovalCard{Task: t, ProposalID: id, ActionType: p.Action, Reason: p.Reason, Params: params}
	for _, a := range p.Attachments {
		content := sha256.Sum256(a.Content)
		c.Attachments = append(c.Attachments, signature.Attachment{Name: a.Name, SHA256: hex.EncodeToString(content[:]), Size: int64(len(a.Content))})
	}
	if c.Message, err = readMessage(message); err != nil {
		return nil, err
	}
	c, err = c.Identify(sum)
	return &c, err
}

// readMessage는 게시기가 비교할 수 있는 필드만 있는 카드를 읽는다. 모르는 필드를 버리면 접수된 것과 다른 카드가 올라간다.
func readMessage(data jsontext.Value) (card.Message, error) {
	var m card.Message
	if err := json.UnmarshalRead(bytes.NewReader(data), &m, json.RejectUnknownMembers(true)); err != nil {
		return card.Message{}, errors.New("message를 읽을 수 없음")
	}
	return m, nil
}

func fail(kind, format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), kind, nil)
}
