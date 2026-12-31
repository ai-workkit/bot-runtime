package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-record/record"

	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/propose"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

// waits는 h의 처리기가 actions를 제안하고 온톨로지가 모두 접수하게 한다. 제안의 id는 액션 이름이고 기한은 한 시간 뒤다.
func (h *harness) waits(t *testing.T, actions ...string) {
	h.proposes(t, actions...)
	h.propose = func(p handler.ProposedAction) (propose.Receipt, error) {
		r := pending(job("deploy-verify"), p, p.Action)
		r.ExpiresAt = h.env.Now().Add(time.Hour).UTC()
		return r, nil
	}
}

// 답과 카드를 올린 뒤에 결정을 기다린다. 실행된 제안만 성공이다.
func TestRun_WaitsForDecision(t *testing.T) {
	for name, c := range map[string]struct {
		decision publish.Decision
		approval any
		refusal  any
		kind     string
	}{
		"실행됨":        {publish.Decision{Status: propose.StatusExecuted, Executed: true}, "approved", nil, ""},
		"거절":         {publish.Decision{Status: propose.StatusRejected}, "rejected", nil, ErrTypeNotApproved},
		"만료로 기록됨":    {publish.Decision{Status: propose.StatusExpired}, "expired", nil, ErrTypeNotApproved},
		"기한까지 결정 없음": {publish.Decision{Status: propose.StatusPending}, "expired", nil, ErrTypeNotApproved},
		"승인됐지만 실행 결과가 없음": {publish.Decision{Status: propose.StatusApproved}, "approved", nil, ErrTypeNotApproved},
		"실행이 실패함":         {publish.Decision{Status: propose.StatusFailed, Refusal: "api_error", Executed: true}, "approved", "api_error", ErrTypeNotApproved},
		"승인 전에 실패함":       {publish.Decision{Status: propose.StatusFailed}, nil, nil, ErrTypeNotApproved},
		"뒤에 거부됨":          {publish.Decision{Status: propose.StatusRefused, Refusal: "gate:closed"}, nil, "gate_closed", ErrTypeRefused},
	} {
		t.Run(name, func(t *testing.T) {
			j := job("deploy-verify")
			h := newHarness(t, j)
			h.waits(t, "create_issue")
			var asked publish.Waiting
			h.decide = func(_ context.Context, w publish.Waiting) (publish.Decision, error) {
				asked = w
				return c.decision, nil
			}
			err := h.run(&j, State{})
			if (err == nil) != (c.kind == "") || errType(err) != c.kind {
				t.Errorf("오류 %v, 기대값 %q", err, c.kind)
			}
			if !slices.Equal(h.names(), []string{handler.ActivityName, propose.Activity, publish.CardActivity, publish.OutputActivity, publish.DecisionActivity}) {
				t.Fatalf("부른 활동 %v", h.names())
			}
			// 기한 한 시간에 늦은 결과 5분과 장애 10분
			wait := h.calls[4]
			if asked.BotID != j.BotID || asked.ProposalID != "create_issue" || wait.queue != publish.TaskQueue || wait.bound < 74*time.Minute || wait.bound > 76*time.Minute {
				t.Errorf("%+v %+v", asked, wait)
			}
			status := map[bool]string{true: "success", false: "failure"}[c.kind == ""]
			for _, got := range append(h.steps(), h.record(t)) {
				if got[record.ProposalID] != "create_issue" || got[record.ApprovalStatus] != c.approval || got[record.Refusal] != c.refusal {
					t.Errorf("기록 %v", got)
				}
			}
			if got := h.record(t); got[record.ExecutionStatus] != status || got[runrecord.PublishedRef] != "900" || got["bot.example.files"] != int64(3) {
				t.Errorf("기록 %v", got)
			}
		})
	}
}

// 상태를 읽지 못한 제안은 성공이 아니다. 마지막으로 안 상태를 남긴다.
func TestRun_UnreadableDecision(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.waits(t, "create_issue")
	h.decide = func(context.Context, publish.Waiting) (publish.Decision, error) {
		return publish.Decision{}, temporal.NewNonRetryableApplicationError("HTTP 404", publish.ErrTypeStatusRefused, nil)
	}
	if err := h.run(&j, State{}); errType(err) != publish.ErrTypeStatusRefused {
		t.Errorf("오류 %v", err)
	}
	if got := h.record(t); got[record.ApprovalStatus] != "pending" || got[record.ProposalID] != "create_issue" || got[record.ExecutionStatus] != "failure" {
		t.Errorf("기록 %v", got)
	}
}

// 앞에서 실패한 실행도 접수된 제안은 기다린다. 오류는 앞의 것이다.
func TestRun_WaitsAfterFailure(t *testing.T) {
	stop := temporal.NewNonRetryableApplicationError("실패", "stopped", nil)
	for name, c := range map[string]struct {
		set    func(h *harness)
		kind   string
		posted int
	}{
		"다른 제안이 거부됨": {func(h *harness) {
			submit := h.propose
			h.propose = func(p handler.ProposedAction) (propose.Receipt, error) {
				if p.Action == "second" {
					return propose.Receipt{Status: propose.StatusRefused, Refusal: propose.RefusalAction}, nil
				}
				return submit(p)
			}
		}, ErrTypeRefused, 0},
		"다음 제안을 내지 못함": {func(h *harness) {
			submit := h.propose
			h.propose = func(p handler.ProposedAction) (propose.Receipt, error) {
				if p.Action == "second" {
					return propose.Receipt{}, stop
				}
				return submit(p)
			}
		}, "stopped", 0},
		"답을 게시하지 못함": {func(h *harness) {
			h.publish = func(context.Context) (publish.Receipt, error) { return publish.Receipt{}, stop }
		}, "stopped", 1},
	} {
		t.Run(name, func(t *testing.T) {
			j := job("deploy-verify")
			h := newHarness(t, j)
			h.waits(t, "first", "second")
			c.set(h)
			h.decide = func(context.Context, publish.Waiting) (publish.Decision, error) {
				return publish.Decision{Status: propose.StatusRejected}, nil
			}
			if err := h.run(&j, State{}); errType(err) != c.kind || len(h.posted) != c.posted {
				t.Errorf("오류 %v, 게시 %d건", err, len(h.posted))
			}
			steps := h.steps()
			if len(steps) == 0 || steps[0][record.ProposalID] != "first" || steps[0][record.ApprovalStatus] != "rejected" {
				t.Errorf("단계 %v", steps)
			}
		})
	}
}

// 여러 제안은 함께 기다린다. 하나라도 실행되지 않으면 실패다.
func TestRun_WaitsTogether(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.waits(t, "first", "second", "third")
	for id, status := range map[string]string{"first": propose.StatusExecuted, "second": propose.StatusRejected, "third": propose.StatusExecuted} {
		h.env.OnActivity(publish.DecisionActivity, mock.Anything, mock.MatchedBy(func(w publish.Waiting) bool { return w.ProposalID == id })).
			After(40*time.Minute).Return(publish.Decision{Status: status}, nil)
	}
	start := h.env.Now()
	if err := h.run(&j, State{}); errType(err) != ErrTypeNotApproved {
		t.Errorf("오류 %v", err)
	}
	if took := h.env.Now().Sub(start); took > time.Hour {
		t.Errorf("%v 기다림", took)
	}
	var got []any
	for _, s := range h.steps() {
		got = append(got, s[record.ProposalID], s[record.ApprovalStatus])
	}
	if !slices.Equal(got, []any{"first", "approved", "second", "rejected", "third", "approved"}) {
		t.Errorf("단계 %v", got)
	}
}

// 기다리는 중의 취소를 바로 듣고, 제안은 결정되지 않은 것으로 남는다. 운영자의 cancel 명령이 이 길로 온다.
func TestRun_CancelWhileWaiting(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.waits(t, "create_issue")
	h.env.OnActivity(publish.DecisionActivity, mock.Anything, mock.Anything).After(50*time.Minute).Return(publish.Decision{Status: propose.StatusExecuted}, nil)
	h.env.RegisterDelayedCallback(h.env.CancelWorkflow, 10*time.Minute)
	start := h.env.Now()
	if err := h.run(&j, State{}); !temporal.IsCanceledError(err) {
		t.Errorf("오류 %v", err)
	}
	if took := h.env.Now().Sub(start); took > 11*time.Minute {
		t.Errorf("취소한 뒤에도 기다림: %v", took)
	}
	if got := h.record(t); got[runrecord.ErrorType] != "canceled" || got[record.ProposalID] != "create_issue" || got[record.ApprovalStatus] != "pending" {
		t.Errorf("기록 %v", got)
	}
}

// 새 실행으로 넘어가도 제안을 다시 내지 않고 결정을 기다린다.
func TestRun_ContinuesWithProposals(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.waits(t, "create_issue")
	h.env.SetContinueAsNewSuggested(true)
	err := h.run(&j, State{})
	var can *workflow.ContinueAsNewError
	if !errors.As(err, &can) || slices.Contains(h.names(), publish.DecisionActivity) {
		t.Fatalf("오류 %v, 활동 %v", err, h.names())
	}
	var state State
	if err := converter.GetDefaultDataConverter().FromPayloads(can.Input, &j, &state); err != nil {
		t.Fatal(err)
	}
	h = newHarness(t, j)
	h.env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: j.TaskID})
	h.env.SetContinuedExecutionRunID("run-1")
	if err := h.run(&j, state); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.names(), []string{publish.OutputActivity, publish.DecisionActivity}) {
		t.Errorf("부른 활동 %v", h.names())
	}
	if got := h.record(t); got[record.ProposalID] != "create_issue" || got[record.ApprovalStatus] != "approved" || got[record.ExecutionStatus] != "success" {
		t.Errorf("기록 %v", got)
	}
}

// reviews는 h의 처리기가 리뷰를 제안하고 온톨로지가 정책으로 바로 승인하게 한다. 카드는 없다.
func (h *harness) reviews(t *testing.T) {
	h.waits(t, "post_review_comment")
	h.bot = func(j task.Task) (task.Output, runrecord.Partial, []handler.ProposedAction, error) {
		return output(t, j, "답"), part(record.Span{"bot.example.files": 3}), []handler.ProposedAction{{
			Action: "post_review_comment", Reason: "이유", Attachments: []handler.Attachment{{Name: "comments.json", Content: []byte("[]")}},
		}}, nil
	}
	h.propose = func(handler.ProposedAction) (propose.Receipt, error) {
		return propose.Receipt{ProposalID: "p-1", Status: propose.StatusApproved, ExpiresAt: h.env.Now().Add(30 * time.Minute).UTC()}, nil
	}
	h.decide = func(context.Context, publish.Waiting) (publish.Decision, error) {
		return publish.Decision{Status: propose.StatusApproved, Document: true}, nil
	}
}

func posted(id string) runrecord.Partial {
	return part(record.Span{record.ProposalID: "p-1", runrecord.ExternalRef: id})
}

// 승인 문서가 온 리뷰를 게시기로 올린다. 문서는 넘기지 않고 제안 id만 넘긴다.
func TestRun_PostsApprovedReview(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.reviews(t)
	decide := h.decide
	var asked publish.Waiting
	h.decide = func(ctx context.Context, w publish.Waiting) (publish.Decision, error) {
		asked = w
		return decide(ctx, w)
	}
	var got publish.Approved
	h.review = func(a publish.Approved) (publish.Receipt, error) {
		got = a
		return publish.Receipt{Ref: "901", Partial: posted("901")}, nil
	}
	if err := h.run(&j, State{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.names(), []string{handler.ActivityName, propose.Activity, publish.OutputActivity, publish.DecisionActivity, publish.ApprovedActivity}) {
		t.Fatalf("부른 활동 %v", h.names())
	}
	if call := h.calls[4]; call.queue != publish.TaskQueue || call.bound != time.Hour || !asked.Document {
		t.Errorf("%+v %+v", call, asked)
	}
	if got.BotID != j.BotID || got.Task == nil || got.Task.TaskID != j.TaskID || got.ProposalID != "p-1" || len(got.Envelope) != 0 || string(got.Attachments["comments.json"]) != "[]" {
		t.Errorf("넘긴 값 %+v", got)
	}
	for _, r := range append(h.steps(), h.record(t)) {
		if r[record.ProposalID] != "p-1" || r[record.ApprovalStatus] != "approved" || r[runrecord.ExternalRef] != "901" {
			t.Errorf("기록 %v", r)
		}
	}
	if r := h.record(t); r[record.ExecutionStatus] != "success" || r[runrecord.PublishedRef] != "900" {
		t.Errorf("기록 %v", r)
	}
}

// 문서가 없거나 올리지 못한 리뷰는 성공이 아니다. 올라간 리뷰의 id는 실패해도 남는다.
func TestRun_ReviewNotPosted(t *testing.T) {
	for name, c := range map[string]struct {
		decision publish.Decision
		review   error
		kind     string
		calls    int
		ref      any
	}{
		"기한까지 문서가 없음":  {publish.Decision{Status: propose.StatusApproved}, nil, ErrTypeNotApproved, 0, nil},
		"거절됨":          {publish.Decision{Status: propose.StatusRejected}, nil, ErrTypeNotApproved, 0, nil},
		"이미 실행됨":       {publish.Decision{Status: propose.StatusExecuted, Executed: true}, nil, "", 0, nil},
		"검사에 걸림":       {publish.Decision{Status: propose.StatusApproved, Document: true}, temporal.NewNonRetryableApplicationError("x", publish.ErrTypeRejected, nil, runrecord.Partial{}), publish.ErrTypeRejected, 1, nil},
		"올린 뒤 확인하지 못함": {publish.Decision{Status: propose.StatusApproved, Document: true}, temporal.NewNonRetryableApplicationError("x", publish.ErrTypeUnconfirmed, nil, posted("901")), publish.ErrTypeUnconfirmed, 1, "901"},
	} {
		t.Run(name, func(t *testing.T) {
			j := job("deploy-verify")
			h := newHarness(t, j)
			h.reviews(t)
			h.decide = func(context.Context, publish.Waiting) (publish.Decision, error) { return c.decision, nil }
			calls := 0
			h.review = func(publish.Approved) (publish.Receipt, error) { calls++; return publish.Receipt{}, c.review }
			err := h.run(&j, State{})
			if errType(err) != c.kind || (err == nil) != (c.kind == "") || calls != c.calls {
				t.Errorf("오류 %v, 게시 %d번", err, calls)
			}
			for _, r := range append(h.steps(), h.record(t)) {
				if r[record.ProposalID] != "p-1" || r[runrecord.ExternalRef] != c.ref {
					t.Errorf("기록 %v", r)
				}
			}
		})
	}
}

// 답 게시가 먼저 실패해도 리뷰가 올라갔는지 모른다는 사실이 그 제안의 단계에 남는다. 실행의 오류는 앞의 것이다.
func TestRun_KeepsReviewFailure(t *testing.T) {
	stop := temporal.NewNonRetryableApplicationError("실패", "stopped", nil)
	for name, c := range map[string]struct {
		review error
		kind   any
	}{
		"올라갔는지 모름":   {temporal.NewNonRetryableApplicationError("비밀 본문", publish.ErrTypeUnknown, nil, runrecord.Partial{}), publish.ErrTypeUnknown},
		"정해진 이름이 아님": {temporal.NewNonRetryableApplicationError("비밀 본문", "비밀 본문", nil), "unknown"},
		"올림":         {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			j := job("deploy-verify")
			h := newHarness(t, j)
			h.reviews(t)
			h.publish = func(context.Context) (publish.Receipt, error) { return publish.Receipt{}, stop }
			h.review = func(publish.Approved) (publish.Receipt, error) { return publish.Receipt{}, c.review }
			if err := h.run(&j, State{}); errType(err) != "stopped" {
				t.Errorf("오류 %v", err)
			}
			steps, run := h.steps(), h.record(t)
			if len(steps) != 1 || steps[0][record.ProposalID] != "p-1" || steps[0][runrecord.ErrorType] != c.kind || run[runrecord.ErrorType] != "stopped" {
				t.Errorf("단계 %v, 기록 %v", steps, run)
			}
			for _, attrs := range append(steps, run) {
				if strings.Contains(fmt.Sprint(attrs), "비밀") {
					t.Errorf("오류의 글이 기록에 있음: %v", attrs)
				}
			}
		})
	}
}

// 여러 제안의 리뷰 id는 그 제안의 단계에 남는다. 먼저 난 다른 오류로 끝나도 같다.
func TestRun_ReviewAmongProposals(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.reviews(t)
	submit, decide := h.propose, h.decide
	h.proposes(t, "create_issue", "post_review_comment")
	h.propose = func(p handler.ProposedAction) (propose.Receipt, error) {
		if p.Action == "create_issue" {
			r := pending(j, p, "p-0")
			r.ExpiresAt = h.env.Now().Add(time.Hour).UTC()
			return r, nil
		}
		return submit(p)
	}
	h.decide = func(ctx context.Context, w publish.Waiting) (publish.Decision, error) {
		if w.Document != (w.ProposalID == "p-1") {
			t.Errorf("%+v", w)
		}
		if w.ProposalID == "p-0" {
			return publish.Decision{Status: propose.StatusRejected}, nil
		}
		return decide(ctx, w)
	}
	h.review = func(publish.Approved) (publish.Receipt, error) {
		return publish.Receipt{}, temporal.NewNonRetryableApplicationError("x", publish.ErrTypeUnconfirmed, nil, posted("901"))
	}
	if err := h.run(&j, State{}); errType(err) != ErrTypeNotApproved {
		t.Errorf("오류 %v", err)
	}
	steps := h.steps()
	if len(steps) != 2 || steps[0][runrecord.ExternalRef] != nil || steps[1][record.ProposalID] != "p-1" || steps[1][runrecord.ExternalRef] != "901" ||
		steps[0][runrecord.ErrorType] != ErrTypeNotApproved || steps[1][runrecord.ErrorType] != publish.ErrTypeUnconfirmed {
		t.Errorf("단계 %v", steps)
	}
}
