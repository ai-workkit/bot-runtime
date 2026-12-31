package workflow

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"time"

	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-record/record"

	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/propose"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

// submit은 제안을 차례로 내고 접수된 것의 승인 카드를 올린 뒤, 결과를 더한 기록을 돌려준다.
// 거부된 제안이 있어도 나머지를 내고, 하나라도 거부되거나 승인 없이 끝났으면 오류다.
func submit(ctx workflow.Context, t task.Task, proposals []handler.ProposedAction, part jsontext.Value) (jsontext.Value, error) {
	if len(proposals) == 0 {
		return part, nil
	}
	var run record.Run
	var refused, closed []string
	var stopped error
	for _, p := range proposals {
		start := workflow.Now(ctx)
		r, err := propose.Submit(ctx, t, p)
		if stopped = err; err != nil {
			break
		}
		if r.Card != nil {
			posting := workflow.WithActivityOptions(ctx, publish.Options())
			stopped = workflow.ExecuteActivity(posting, publish.CardActivity, *r.Card).Get(ctx, nil)
		}
		run.Steps = append(run.Steps, record.Step{Name: "proposal", Start: start, End: workflow.Now(ctx), Attrs: attrsOf(r)})
		switch r.Status {
		case propose.StatusPending, propose.StatusApproved, propose.StatusExecuted:
		case propose.StatusRefused:
			refused = append(refused, r.Refusal)
		default:
			closed = append(closed, r.Status)
		}
		if stopped != nil {
			break
		}
	}
	if len(proposals) == 1 && len(run.Steps) == 1 { // 여럿이면 실행의 속성 하나가 어느 제안의 것인지 알 수 없다
		run.Attrs = run.Steps[0].Attrs
	}
	data, err := json.Marshal(run)
	if err == nil {
		data, err = runrecord.Merge(part, data)
	}
	switch {
	case err != nil:
		return part, failure(runrecord.ErrType, "제안을 냈지만 기록을 합치지 못함: %v", err)
	case stopped != nil:
		return data, stopped
	case len(refused) > 0:
		return data, failure(ErrTypeRefused, "제안 %d건 중 %d건이 거부됨: %s", len(proposals), len(refused), strings.Join(refused, ", "))
	case len(closed) > 0:
		return data, failure(ErrTypeNotApproved, "제안 %d건 중 %d건이 승인 없이 끝남: %s", len(proposals), len(closed), strings.Join(closed, ", "))
	}
	return data, nil
}

// approvalStatus는 온톨로지의 제안 상태를 bot.approval_status로 바꾼다. 없는 상태는 승인됐는지 알 수 없어 적지 않는다.
var approvalStatus = map[string]string{
	propose.StatusPending: "pending", propose.StatusApproved: "approved", propose.StatusExecuted: "approved",
	propose.StatusRejected: "rejected", propose.StatusExpired: "expired",
}

func attrsOf(r propose.Receipt) record.Span {
	attrs := record.Span{}
	if r.ProposalID != "" {
		attrs[record.ProposalID] = r.ProposalID
	}
	if r.Refusal != "" {
		attrs[record.Refusal] = recordable(r.Refusal)
	}
	if status := approvalStatus[r.Status]; status != "" {
		attrs[record.ApprovalStatus] = status
		attrs[record.ApprovalExpiresAt] = r.ExpiresAt.Format(time.RFC3339)
	}
	if r.Card != nil {
		attrs[record.ActionTypeVersion] = r.Card.TypeVersion
	}
	return attrs
}

// recordable은 거부 코드를 bot-record가 받는 모양으로 바꾼다. 콜론은 validation: 뒤의 하나만 받는다.
func recordable(refusal string) string {
	if strings.HasPrefix(refusal, "validation:") {
		return refusal
	}
	return strings.ReplaceAll(refusal, ":", "_")
}
