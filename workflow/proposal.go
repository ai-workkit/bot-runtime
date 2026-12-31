package workflow

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"regexp"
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

// awaitProposals는 제안의 결정을 기다리기 전에 시작한 실행을 나누는 버전의 이름이다.
const awaitProposals = "await-proposals"

// proposal은 이 실행이 낸 제안 하나다. Waiting이 있으면 아직 끝나지 않았다.
type proposal struct {
	Step    record.Step      `json:"step"`
	Waiting *publish.Waiting `json:"waiting,omitempty"`
	// Attachments는 게시기가 실행하는 액션에만 있다. 승인된 뒤 승인 문서와 함께 게시기에 넘긴다.
	Attachments map[string][]byte `json:"attachments,omitempty"`
}

// submit은 제안을 차례로 내고 접수된 것의 승인 카드를 올린다. 오류여도 그때까지 낸 제안을 돌려준다.
// 거부된 제안이 있어도 나머지를 내고, 하나라도 거부되거나 실행되지 않고 끝났으면 오류다.
func submit(ctx workflow.Context, t task.Task, actions []handler.ProposedAction) ([]proposal, error) {
	var made []proposal
	var refused, closed []string
	var stopped error
	waiting := false
	for _, a := range actions {
		start := workflow.Now(ctx)
		r, err := propose.Submit(ctx, t, a)
		if stopped = err; err != nil {
			break
		}
		if r.Card != nil {
			posting := workflow.WithActivityOptions(ctx, publish.Options())
			stopped = workflow.ExecuteActivity(posting, publish.CardActivity, *r.Card).Get(ctx, nil)
		}
		p := proposal{Step: record.Step{Name: "proposal", Start: start, End: workflow.Now(ctx), Attrs: attrsOf(r)}}
		switch r.Status {
		case propose.StatusPending, propose.StatusApproved:
			waiting = true
			p.Waiting = &publish.Waiting{BotID: t.BotID, ProposalID: r.ProposalID, ExpiresAt: r.ExpiresAt}
			if a.Action == publish.ReviewDefinition.Action {
				p.Waiting.Document = true
				p.Attachments = map[string][]byte{}
				for _, file := range a.Attachments {
					p.Attachments[file.Name] = file.Content
				}
			}
		case propose.StatusExecuted:
		case propose.StatusRefused:
			refused = append(refused, r.Refusal)
		default:
			closed = append(closed, r.Status)
		}
		made = append(made, p)
		if stopped != nil {
			break
		}
	}
	if waiting && workflow.GetVersion(ctx, awaitProposals, workflow.DefaultVersion, 1) == workflow.DefaultVersion {
		for i := range made {
			made[i].Waiting = nil
		}
	}
	switch {
	case stopped != nil:
		return made, stopped
	case len(refused) > 0:
		return made, failure(ErrTypeRefused, "제안 %d건 중 %d건이 거부됨: %s", len(actions), len(refused), strings.Join(refused, ", "))
	case len(closed) > 0:
		return made, failure(ErrTypeNotApproved, "제안 %d건 중 %d건이 실행되지 않고 끝남: %s", len(actions), len(closed), strings.Join(closed, ", "))
	}
	return made, nil
}

// settle은 끝나지 않은 제안을 함께 기다리고, 제안의 결과를 더한 기록을 돌려준다.
// 앞에서 실패한 실행도 이미 접수된 제안은 끝까지 기다린다. 오류는 앞의 것이 먼저다.
func settle(ctx workflow.Context, t task.Task, made []proposal, part jsontext.Value, err error) (jsontext.Value, error) {
	if len(made) == 0 {
		return part, err
	}
	failed := make([]error, len(made))
	waiting := workflow.NewWaitGroup(ctx)
	for i := range made {
		if made[i].Waiting == nil {
			continue
		}
		waiting.Add(1)
		workflow.Go(ctx, func(ctx workflow.Context) {
			defer waiting.Done()
			failed[i] = made[i].await(ctx, t)
		})
	}
	waiting.Wait(ctx)
	var run record.Run
	for i, p := range made {
		if failed[i] != nil { // 실행의 오류는 앞의 것 하나라, 올라갔는지 모르는 리뷰가 가려지지 않게 단계에도 남긴다
			p.Step.Attrs[runrecord.ErrorType] = failureKind(failed[i])
		}
		run.Steps = append(run.Steps, p.Step)
		if err == nil {
			err = failed[i]
		}
	}
	if len(made) == 1 { // 여럿이면 실행의 속성 하나가 어느 제안의 것인지 알 수 없다
		run.Attrs = made[0].Step.Attrs // 오류 종류는 runrecord.Execute가 실행의 것으로 바꾼다
	}
	data, merge := json.Marshal(run)
	if merge == nil {
		data, merge = runrecord.Merge(part, data)
	}
	if merge != nil {
		return part, failure(runrecord.ErrType, "제안을 냈지만 기록을 합치지 못함: %v", merge)
	}
	return data, err
}

// await는 제안이 끝날 때까지 기다리고 마지막 상태를 단계에 적는다. 승인된 리뷰는 게시기로 올린다. 실행된 제안만 오류가 없다.
func (p *proposal) await(ctx workflow.Context, t task.Task) error {
	id := p.Waiting.ProposalID
	d, err := publish.AwaitDecision(ctx, *p.Waiting)
	p.Step.End = workflow.Now(ctx)
	if err != nil {
		return err
	}
	status := d.Status
	if status == propose.StatusPending { // 만료를 기록하는 쪽이 없다. 기한이 지난 승인 문서는 실행기가 받지 않는다
		status = propose.StatusExpired
	}
	approval := approvalStatus[status]
	if d.Executed { // 실행이 실패해도 승인된 제안이다
		approval = approvalStatus[propose.StatusApproved]
	}
	delete(p.Step.Attrs, record.ApprovalStatus)
	if approval != "" {
		p.Step.Attrs[record.ApprovalStatus] = approval
	}
	if d.Refusal != "" {
		p.Step.Attrs[record.Refusal] = recordable(d.Refusal)
	}
	if d.Document {
		return p.publish(ctx, t)
	}
	switch status {
	case propose.StatusExecuted:
		return nil
	case propose.StatusRefused:
		return failure(ErrTypeRefused, "제안 %s이 거부됨: %s", id, d.Refusal)
	case propose.StatusApproved:
		return failure(ErrTypeNotApproved, "승인된 제안 %s의 실행 결과가 기한까지 없음", id)
	}
	return failure(ErrTypeNotApproved, "제안 %s이 실행되지 않고 끝남: %s", id, status)
}

// publish는 승인된 리뷰를 올리고 리뷰 id를 단계에 적는다. 올린 뒤에 실패해도 id를 적는다.
func (p *proposal) publish(ctx workflow.Context, t task.Task) error {
	ctx = workflow.WithActivityOptions(ctx, publish.Options())
	var receipt publish.Receipt
	err := workflow.ExecuteActivity(ctx, publish.ApprovedActivity, publish.Approved{
		BotID: t.BotID, Task: &t, ProposalID: p.Waiting.ProposalID, Attachments: p.Attachments,
	}).Get(ctx, &receipt)
	p.Step.End = workflow.Now(ctx)
	part := receipt.Run
	if err != nil {
		part = runrecord.PartOf(err)
	}
	if len(part) == 0 {
		return err
	}
	posted, unread := record.DecodeRun(bytes.NewReader(part))
	if ref, ok := posted.Attrs[runrecord.ExternalRef]; ok {
		p.Step.Attrs[runrecord.ExternalRef] = ref
	}
	if err == nil && unread != nil { // 리뷰는 올라갔다. id를 남기지 못한 실행을 성공이라 적지 않는다
		return failure(runrecord.ErrType, "제안 %s의 리뷰를 올린 기록을 읽지 못함: %v", p.Waiting.ProposalID, unread)
	}
	return err
}

var failureKindRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// failureKind는 단계에 남기는 오류 종류다. 이름의 형식이 아니면 옮기지 않는다.
func failureKind(err error) string {
	if _, kind := runrecord.Outcome(err); failureKindRE.MatchString(kind) {
		return kind
	}
	return "unknown"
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
