package workflow

import (
	"context"
	"errors"
	"slices"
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
