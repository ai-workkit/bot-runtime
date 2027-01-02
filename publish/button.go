package publish

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/ai-workkit/bot-runtime/publish/reply"
)

const (
	notApplied = "반영하지 않음: "
	tryAgain   = "승인 게이트가 지금 판단할 수 없음. 잠시 뒤 다시 누르면 됨"
	newOne     = " 새 제안이 필요함"
	noAnswer   = "승인 게이트의 답을 받지 못함. 반영됐을 수 있음. 다시 누르면 결과를 알 수 있음"
	noEvidence = notApplied + "승인 전에 볼 근거를 이 버전은 보여 주지 못함"
	badAnswer  = "승인 게이트의 답을 읽지 못함. 반영되지 않았을 수 있음"
)

// buttonText는 승인 게이트의 outcome과 code에 맞는 글이다. 게이트의 값을 글에 그대로 옮기지 않는다.
var buttonText = map[[2]string]string{
	{"signed", ""}:   "승인됨. 승인 문서를 실행기에 넘김",
	{"rejected", ""}: "제안을 거절함",

	{"refused", "self_approval"}:     notApplied + "자기가 요청한 제안은 승인할 수 없음",
	{"refused", "not_allowed"}:       notApplied + "이 제안을 승인하거나 거절할 역할이 없음",
	{"refused", "owner_unknown"}:     notApplied + "대상의 소유 팀을 찾지 못해 아무도 승인하거나 거절할 수 없음",
	{"refused", "duplicate_click"}:   "이미 승인을 기록한 제안임",
	{"refused", "already_executed"}:  notApplied + "이미 처리가 끝난 제안임",
	{"refused", "rejected"}:          notApplied + "이미 거절된 제안임",
	{"refused", "card_mismatch"}:     notApplied + "카드가 접수한 제안과 다름",
	{"refused", "sha_mismatch"}:      notApplied + "대상의 커밋이 바뀜." + newOne,
	{"refused", "sign_rule_refused"}: notApplied + "서명 직전에 다시 확인한 규칙에 맞지 않음",
	{"refused", "expired"}:           notApplied + "기한이 지남." + newOne,
	{"refused", "other"}:             notApplied + "승인 게이트가 거부함",
	{"failed", "sign_failed"}:        "승인 문서에 서명하지 못하고 제안이 끝남." + newOne,
	{"failed", "delivery_failed"}:    "승인 문서를 실행기에 넘기지 못하고 제안이 끝남." + newOne,

	// 근거는 누른 사람만 볼 수 있는 값이라 이 길로 넘어오지 않는다.
	{"confirm", ""}:                 noEvidence,
	{"confirm", "evidence_changed"}: noEvidence,

	{"", ""}:                       noAnswer,
	{"", "wrong_app"}:              notApplied + "승인 앱의 버튼이 아님",
	{"", "unknown_user"}:           notApplied + "승인 게이트에 등록되지 않은 사용자임",
	{"", "unknown_proposal"}:       notApplied + "접수하지 않은 제안임",
	{"", "proposal_changed"}:       notApplied + "접수한 뒤 제안의 내용이 바뀜." + newOne,
	{"", "proposal_unavailable"}:   tryAgain,
	{"", "role_unavailable"}:       tryAgain,
	{"", "store_unavailable"}:      tryAgain,
	{"", "sign_check_unavailable"}: tryAgain,
	{"", "evidence_unavailable"}:   tryAgain,
}

func textOf(r reply.Reply) string {
	if r.Outcome == "recorded" {
		return fmt.Sprintf("승인을 기록함. 필요한 %d명 가운데 %d명이 승인함", r.Required, r.Approvals)
	}
	if text := buttonText[[2]string{r.Outcome, r.Code}]; text != "" {
		return text
	}
	return badAnswer
}

// Replier는 승인 버튼을 누른 사람에게만 보이는 결과를 response_url로 보낸다. 토큰을 쓰지 않는다.
type Replier struct{ client *http.Client }

// NewReplier의 client는 reply.BaseURL을 넘겨 netout.New가 만든 것이다.
func NewReplier(client *http.Client) *Replier { return &Replier{withoutRedirects(client)} }

// Post는 결과 하나를 보낸다. (*reply.Store).Send에 넘긴다.
func (p *Replier) Post(ctx context.Context, r reply.Reply) error {
	if err := reply.CheckURL(r.URL); err != nil {
		return err
	}
	_, err := call(ctx, p.client, nil, http.MethodPost, r.URL, struct {
		Type    string `json:"response_type"`
		Replace bool   `json:"replace_original"` // 카드를 지우지 않는다
		Text    string `json:"text"`
	}{"ephemeral", false, textOf(r)}, nil)
	if unsent, ok := errors.AsType[*sendError](err); ok && unsent.retry {
		return fmt.Errorf("%w: %w", reply.ErrRetry, err)
	}
	return err
}
