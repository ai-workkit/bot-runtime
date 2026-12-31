// Package workbot은 work-bot의 bot.Handle을 이 런타임의 처리기로 잇는다. 계약은 docs/design/tasks/rt-workbot.md.
package workbot

import (
	"context"
	"errors"
	"regexp"

	"github.com/ai-workkit/bot-record/record"
	"github.com/ai-workkit/work-bot/bot"
	"github.com/ai-workkit/work-bot/route"
	workrecord "github.com/ai-workkit/work-bot/runrecord"
	"github.com/ai-workkit/work-bot/slackevent"
	"go.temporal.io/sdk/activity"

	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

// Config의 필드는 모두 필수다.
type Config struct {
	// Threads는 부른 뒤에 사람이 이미 답했는지 본다. 워커는 Slack 토큰을 갖지 않으므로 읽기 전용 프록시를 거쳐야 한다.
	Threads route.ThreadReader
	// Queries는 온톨로지 저장된 질의를 부를 프록시를 이 실행의 토큰으로 연다. 이슈를 찾을 때만 부르고, 성공하면 stop을 한 번 부른다.
	Queries func(ctx context.Context, t task.Task) (tools Toolbox, stop func() error, err error)
	// Team은 이슈를 찾을 팀의 slug다.
	Team string
}

// Handler는 멘션 하나에 답 카드 하나를 낸다. 모델을 부르지 않는다.
type Handler struct {
	c     Config
	rules *route.Rules
}

// slug는 저장된 질의의 string 파라미터가 받는 글자다.
var slug = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// New는 설정을 검사하고 work-bot에 든 분기 규칙을 읽는다.
func New(c Config) (*Handler, error) {
	if c.Threads == nil || c.Queries == nil || !slug.MatchString(c.Team) {
		return nil, errors.New("workbot: 스레드 읽기, 온톨로지 질의, 팀의 slug가 모두 필요함")
	}
	rules, err := route.Default()
	if err != nil {
		return nil, err
	}
	return &Handler{c, rules}, nil
}

// Handle은 handler.Handler다.
func (h *Handler) Handle(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
	if t.Input == nil {
		return task.Output{}, nil, errors.New("이벤트 없이 시작한 실행")
	}
	ev, err := slackevent.Parse(t.Input.Body)
	if err != nil {
		return task.Output{}, nil, err
	}
	issues := &issues{c: h.c, task: t}
	b := bot.Bot{Rules: h.rules, Threads: h.c.Threads, Lookups: map[route.Handler]bot.Lookup{route.IssueLookup: issues}}
	res, err := b.Handle(ctx, ev)
	runrecord.Set(ctx, workrecord.Attrs(res))
	if err != nil {
		return task.Output{}, nil, err
	}
	runrecord.Set(ctx, record.Span{record.ExecutionStatus: res.Status})
	if res.LookupErr != nil && activity.IsActivity(ctx) {
		activity.GetLogger(ctx).Error("이슈 조회 실패", "task_id", t.TaskID, "error", res.LookupErr)
	}

	result := task.Result{ReadOrigins: issues.origins}
	if res.Card != nil { // 사람이 이미 답했으면 카드가 없고, 본문이 비면 게시하지 않는다
		result.Body, result.EvidenceRefs = mrkdwn(res.Card.Blocks), res.Card.EvidenceIDs
	}
	out, err := t.NewOutput(result)
	return out, nil, err
}
