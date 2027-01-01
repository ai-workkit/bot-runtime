// Package opsboard는 ops-board의 번레이트 알림과 투표를 이 런타임의 처리기로 잇는다. 계약은 docs/design/tasks/rt-opsboard.md.
package opsboard

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ai-workkit/ops-board/alert"
	"github.com/ai-workkit/ops-board/card"
	"github.com/ai-workkit/ops-board/metrics"
	"github.com/ai-workkit/ops-board/rules"

	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/task"
)

// 정의의 예약 이름과 버튼의 action_id다.
const (
	scheduleBurn    = "burn"
	buttonNeeded    = "alert_needed"     // 봐야 했음
	buttonNotNeeded = "alert_not_needed" // 안 봐도 됐음
)

// Config에서 Traces와 Silences는 없어도 된다.
type Config struct {
	// AlertsDB는 알림과 표를 두는 SQLite 파일이다. 없으면 만든다.
	AlertsDB string
	Burn     rules.Burn
	Card     rules.Card
	Metrics  metrics.Querier
	Traces   card.TraceFinder // nil이면 카드에 「설정 없음」으로 적는다
	Silences alert.Silences   // nil이면 음소거를 확인하지 않고 모두 낸다
}

// Handler는 예약에는 알림 카드를, 버튼에는 표를 남긴다. 모델을 부르지 않는다.
type Handler struct{ c Config }

// New는 필수 설정이 있는지 본다.
func New(c Config) (*Handler, error) {
	if c.AlertsDB == "" || c.Burn.ID == "" || c.Card.ID == "" || c.Metrics == nil {
		return nil, errors.New("opsboard: 알림 저장소 파일, 번레이트 규칙, 카드 규칙, 지표 조회가 모두 필요함")
	}
	return &Handler{c}, nil
}

// Handle은 handler.Handler다.
func (h *Handler) Handle(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
	var body string
	var err error
	switch ref := t.EventRef; {
	case ref.Source == "schedule" && ref.Type == scheduleBurn:
		body, err = h.burn(ctx, t.TaskID, time.Now().Truncate(time.Second))
	case ref.Type == event.ButtonPrefix+buttonNeeded:
		err = h.vote(ctx, t, alert.VoteNeeded)
	case ref.Type == event.ButtonPrefix+buttonNotNeeded:
		err = h.vote(ctx, t, alert.VoteNotNeeded)
	default:
		err = fmt.Errorf("이 처리기에 없는 트리거: %s %s", ref.Source, ref.Type)
	}
	if err != nil {
		return task.Output{}, nil, err
	}
	out, err := t.NewOutput(task.Result{Body: body})
	return out, nil, err
}

// store는 알림 저장소를 열어 use를 부르고 닫는다.
func (h *Handler) store(ctx context.Context, use func(*alert.Store) error) (err error) {
	s, err := alert.Open(ctx, h.c.AlertsDB)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Close()) }()
	return use(s)
}
