package publish

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/ai-workkit/bot-approval/signature"

	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
)

const executionTimeout = 10 * time.Second // 온톨로지는 5초 안에 답한다. 측정값이 아니다

// Executions는 승인된 게시의 결과를 온톨로지의 Execution 객체로 남긴다.
// 계약: ontology docs/design/proposals.md의 POST /v1/proposals/{id}/executions
type Executions struct {
	client  *signedhttp.Client
	version string
}

var (
	versionRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	proposalIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	errorCodeRE  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

// NewExecutions는 주소와 키를 확인한다. version은 게시기 이미지를 만든 커밋이고 executor_version에 남는다.
func NewExecutions(c signedhttp.Config, version string) (*Executions, error) {
	if !versionRE.MatchString(version) {
		return nil, errors.New("publish: 게시기의 버전이 비었거나 형식이 틀림")
	}
	client, err := signedhttp.New(c, "publisher", "v1/proposals") // 정의의 executor
	if err != nil {
		return nil, fmt.Errorf("publish: 온톨로지의 %w", err)
	}
	return &Executions{client, version}, nil
}

// execution은 확정한 실행 하나다. 온톨로지는 같은 nonce에 result와 external_ref가 같으면 다시 보낸 것으로 본다.
type execution struct {
	Nonce           string `json:"nonce"`
	KeyID           string `json:"key_id"`
	ExecutorVersion string `json:"executor_version"`
	StartedAt       int64  `json:"started_at"`
	FinishedAt      int64  `json:"finished_at"`
	Result          string `json:"result"`
	Reason          string `json:"reason"` // bot-guard의 판정 이유와 같은 코드
	ExternalRef     string `json:"external_ref"`
}

// unrecordedError는 게시의 결과를 온톨로지에 남기지 못한 오류다.
type unrecordedError struct {
	reason string
	retry  bool
}

func (e *unrecordedError) Error() string {
	return "온톨로지에 실행 결과를 남기지 못함: " + e.reason
}

func (e *Executions) record(ctx context.Context, proposalID string, x execution) *unrecordedError {
	if !proposalIDRE.MatchString(proposalID) {
		return &unrecordedError{"제안 id의 형식이 틀림", false}
	}
	x.ExecutorVersion = e.version
	body, err := json.Marshal(x)
	if err != nil {
		return &unrecordedError{err.Error(), false}
	}
	ctx, cancel := context.WithTimeout(ctx, executionTimeout)
	defer cancel()
	status, data, err := e.client.At(proposalID+"/executions").Post(ctx, body)
	if err != nil {
		return &unrecordedError{err.Error(), true}
	}
	if status == http.StatusOK {
		return nil
	}
	var answer struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(data, &answer) != nil || !errorCodeRE.MatchString(answer.Code) {
		answer.Code = "" // 모르는 형식의 값을 오류에 옮기지 않는다
	}
	return &unrecordedError{fmt.Sprintf("HTTP %d: code %q", status, answer.Code), status >= 500 || status == http.StatusTooManyRequests}
}

// unsettledError는 올리지 않은 것을 온톨로지에 남기지 못한 거부다. 종류는 거부의 것이고, 다시 시도해도 올리지 않는다.
type unsettledError struct {
	refusal, lost error
	retry         bool
}

func (e *unsettledError) Error() string { return e.refusal.Error() + ". " + e.lost.Error() }
func (e *unsettledError) Unwrap() error { return e.refusal }

// refusalOf는 올라가지 않은 것이 확실하고 다시 시도하지 않는 실패의 이유다. 아니면 빈 값이다.
// readback_으로 시작하는 이름은 온콜을 부르므로 쓰지 않는다.
func refusalOf(err error) string {
	if errors.Is(err, errUnknown) {
		return ""
	}
	if rejected, ok := errors.AsType[*RejectError](err); ok {
		return "publish_" + rejected.Rule
	}
	if sent, ok := errors.AsType[*sendError](err); ok && !sent.retry {
		return ErrTypeRefused
	}
	return ""
}

// refuse는 올리지 않기로 확정한 거부를 온톨로지에 실패로 남긴다. 남기지 않으면 제안이 approved로 남아 그 PR의 다음 제안을 막는다.
// 남기기 전에 게시를 막는다. 남기지 못해 다시 시도하는 사이 거부한 까닭이 없어져도 올라가지 않는다.
func (p *Publisher) refuse(ctx context.Context, approval signature.Verified, c claim, started, finished time.Time, refusal error) error {
	reason := refusalOf(refusal)
	if p.Executions == nil || reason == "" {
		return refusal
	}
	reason, held, err := p.Once.Refuse(ctx, c, reason)
	if err != nil {
		return &unsettledError{refusal, err, true}
	}
	if !held { // 올렸거나 올렸는지 모르는 제안이다
		return refusal
	}
	if lost := p.Executions.record(ctx, approval.Payload.ProposalID, execution{
		Nonce: approval.Payload.Nonce, KeyID: approval.KeyID, StartedAt: started.Unix(), FinishedAt: finished.Unix(),
		Result: "failed", Reason: reason,
	}); lost != nil {
		return &unsettledError{refusal, lost, lost.retry}
	}
	return refusal
}

// settle은 다시 읽은 결과로 실행을 확정해 남긴다. 확정하지 못했으면 남기지 않고 readback을 그대로 돌려준다.
func (p *Publisher) settle(ctx context.Context, approval signature.Verified, id string, started, finished time.Time, readback error) error {
	x := execution{
		Nonce: approval.Payload.Nonce, KeyID: approval.KeyID, StartedAt: started.Unix(), FinishedAt: finished.Unix(),
		Result: "succeeded", Reason: "readback_ok", ExternalRef: id,
	}
	switch {
	case p.Executions == nil:
		return readback
	case errors.Is(readback, errReadback):
		x.Result, x.Reason = "failed", "readback_mismatch"
	case readback != nil:
		return readback
	}
	if err := p.Executions.record(ctx, approval.Payload.ProposalID, x); err != nil {
		err.reason += fmt.Sprintf(". 올린 리뷰 %s, 다시 읽은 결과: %s", id, x.Reason)
		return err
	}
	return readback
}
