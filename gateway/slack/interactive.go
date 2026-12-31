package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/ai-workkit/bot-approval/card"

	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/gateway"
	"github.com/ai-workkit/bot-runtime/gateway/daily"
	"github.com/ai-workkit/bot-runtime/gateway/slack/approvalgate"
	"github.com/ai-workkit/bot-runtime/gateway/telemetry"
	"github.com/ai-workkit/bot-runtime/inbox"
	"github.com/ai-workkit/bot-runtime/publish/reply"
)

// 봇 정의의 button.action_ids와 같은 형식이다. 승인 버튼의 id에는 점이 있어 여기에 들지 않는다.
var recordActionID = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Interactive는 누른 버튼을 action_id에 따라 승인 게이트나 inbox로 보낸다. 빈 값은 모든 버튼을 거부한다.
type Interactive struct {
	approval *approvalgate.Gate
	record   map[string]bool
}

// NewInteractive는 approval이 nil이면 승인 버튼을, recordActions에 없으면 기록 버튼을 거부하는 Interactive를 만든다.
func NewInteractive(approval *approvalgate.Config, recordActions []string) (Interactive, error) {
	x := Interactive{record: map[string]bool{}}
	for _, id := range recordActions {
		if !recordActionID.MatchString(id) {
			return Interactive{}, fmt.Errorf("slack: 기록 버튼의 action_id 형식이 아님: %q", id)
		}
		x.record[id] = true
	}
	if approval != nil {
		var err error
		if x.approval, err = approvalgate.New(*approval); err != nil {
			return Interactive{}, err
		}
	}
	return x, nil
}

// interact는 버튼이 갈 곳에서 처리된 뒤에만 ack한다. ack하지 않으면 Slack이 누른 사람에게 오류를 보여 준다.
func (c *conn) interact(ctx context.Context, e envelope, receipt *telemetry.Receipt) daily.Result {
	log := c.log.With("envelope_id", e.ID)
	result, answer, err := c.interactive.handle(ctx, c.store, log, e.Payload, receipt)
	if err != nil {
		log.Error("버튼을 처리하지 못해 ack하지 않음", "err", err.Error())
		result = daily.Error
	} else {
		c.ack(ctx, log, e.ID)
	}
	if answer != nil && c.replies != nil {
		c.reply(ctx, log, *answer)
	}
	return result
}

// Replies는 버튼을 누른 사람에게 보일 결과를 게시기에 넘긴다. *reply.Store가 구현한다.
type Replies interface {
	Put(ctx context.Context, r reply.Reply) error
}

// reply는 ack를 보낸 뒤에 부른다. 실패해도 누른 결정과 ack는 바뀌지 않는다.
func (c *conn) reply(ctx context.Context, log *slog.Logger, r reply.Reply) {
	// 게이트가 기한까지 답하지 않은 버튼도 알려야 해서 ctx의 기한을 쓰지 않는다.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), putTimeout)
	defer cancel()
	if err := c.replies.Put(ctx, r); err != nil {
		log.Error("버튼의 결과를 게시기에 넘기지 못함", "err", err.Error())
	}
}

// handle은 승인 버튼이면 누른 사람에게 보일 결과를 오류와 함께 돌려준다.
func (x Interactive) handle(ctx context.Context, store gateway.Store, log *slog.Logger, payload []byte, receipt *telemetry.Receipt) (daily.Result, *reply.Reply, error) {
	var p struct {
		Type        string `json:"type"`
		APIAppID    string `json:"api_app_id"`
		ResponseURL string `json:"response_url"`
		Team        struct {
			ID string `json:"id"`
		} `json:"team"`
		User struct {
			ID     string `json:"id"`
			TeamID string `json:"team_id"`
		} `json:"user"`
		Actions []struct {
			ActionID string `json:"action_id"`
			ActionTS string `json:"action_ts"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", nil, fmt.Errorf("payload 읽기: %w", err)
	}
	if p.Type != "block_actions" || len(p.Actions) != 1 {
		return "", nil, fmt.Errorf("버튼 하나를 누른 것이 아님: type %q, actions %d개", p.Type, len(p.Actions))
	}
	action := p.Actions[0]
	switch id := action.ActionID; {
	case id == card.ActionApprove || id == card.ActionReject:
		receipt.Trace(&event.Received{App: p.APIAppID, Type: p.Type + "." + id})
		if x.approval == nil {
			return "", nil, errors.New("승인 게이트 설정이 없음")
		}
		answer, err := x.approval.Forward(ctx, log, payload)
		result := &reply.Reply{URL: p.ResponseURL, Outcome: answer.Outcome, Code: answer.Code, Approvals: answer.Approvals, Required: answer.Required}
		return daily.Forwarded, result, err
	case !x.record[id]:
		return "", nil, fmt.Errorf("모르는 action_id %q", id)
	}
	team := p.Team.ID
	if team == "" { // 조직에 설치한 앱은 team이 null이다
		team = p.User.TeamID
	}
	if p.APIAppID == "" || team == "" || p.User.ID == "" || action.ActionTS == "" {
		return "", nil, errors.New("api_app_id, 팀 ID, user.id, action_ts 중 빈 값")
	}
	click := strings.Join([]string{team, p.User.ID, action.ActionID, action.ActionTS}, ":")
	received := event.Received{
		Source:    event.SourceSlack,
		App:       p.APIAppID,
		DedupeKey: inbox.SlackKey(p.APIAppID, click, payload),
		Tenant:    team,
		Type:      p.Type + "." + action.ActionID,
		Body:      payload,
	}
	receipt.Trace(&received)
	result, err := store.Put(ctx, received)
	if err != nil {
		return "", nil, fmt.Errorf("inbox 저장: %w", err)
	}
	return daily.Result(result), nil, nil
}
