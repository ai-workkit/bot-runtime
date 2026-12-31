// Package approvalgate는 누른 승인 버튼을 승인 게이트에 넘긴다.
// 계약: docs/design/tasks/rt-slack-interact.md, bot-approval docs/gate-api.md의 POST /v1/interactions
package approvalgate

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
)

// Config는 승인 게이트의 접속 정보다.
type Config = signedhttp.Config

// Gate는 승인 게이트 하나의 클라이언트다.
type Gate struct{ client *signedhttp.Client }

// New는 주소와 키를 확인하고 Gate를 만든다.
func New(c Config) (*Gate, error) {
	client, err := signedhttp.New(c, "runtime", "v1/interactions") // 승인 게이트가 버튼 전달을 허용하는 호출자
	if err != nil {
		return nil, fmt.Errorf("approvalgate: 승인 게이트의 %w", err)
	}
	return &Gate{client}, nil
}

// Answer는 게이트의 답이다. 200으로 답하지 않았으면 Code만, 답을 읽지 못했으면 아무 값도 없다.
type Answer struct {
	Outcome   string `json:"outcome"`
	Code      string `json:"code"`
	Approvals int    `json:"approvals"`
	Required  int    `json:"required"`
}

// Forward는 payload를 바이트 그대로 넘긴다. 게이트가 누른 결정을 반영했다고 답한 때만 오류가 nil이다.
func (g *Gate) Forward(ctx context.Context, log *slog.Logger, payload []byte) (Answer, error) {
	status, data, err := g.client.Post(ctx, payload)
	if err != nil {
		return Answer{}, fmt.Errorf("승인 게이트 호출: %w", err)
	}
	var answer Answer
	err = json.Unmarshal(data, &answer)
	if status != http.StatusOK {
		return Answer{Code: answer.Code}, fmt.Errorf("승인 게이트 응답 HTTP %d: code %q", status, answer.Code)
	}
	if err != nil {
		return Answer{}, fmt.Errorf("승인 게이트 응답 읽기: %w", err)
	}
	switch {
	case answer.Outcome == "recorded", answer.Outcome == "signed", answer.Outcome == "rejected":
	case answer.Outcome == "refused" && answer.Code == "duplicate_click": // 이 사람의 승인은 이미 기록돼 있다
	default:
		return answer, fmt.Errorf("승인 게이트가 누른 결정을 반영하지 않음: outcome %q, code %q", answer.Outcome, answer.Code)
	}
	log.Info("승인 버튼 전달", "outcome", answer.Outcome, "code", answer.Code,
		"approvals", answer.Approvals, "required", answer.Required)
	return answer, nil
}
