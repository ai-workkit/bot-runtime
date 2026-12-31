package opsboard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"regexp"
	"strconv"
	"time"

	"github.com/ai-workkit/bot-record/record"
	"github.com/ai-workkit/ops-board/alert"

	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

// occurrence는 버튼 값 「<알림 지문>/<발생 번호>」다.
var occurrence = regexp.MustCompile(`^([0-9a-f]{64})/([1-9][0-9]{0,8})$`)

// vote는 한 사람의 표를 남긴다. 다시 누르면 마지막 값으로 바뀐다.
func (h *Handler) vote(ctx context.Context, t task.Task, value string) error {
	if t.Input == nil {
		return errors.New("이벤트 없이 시작한 투표")
	}
	var click struct {
		Actions []struct {
			Value string `json:"value"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(t.Input.Body, &click); err != nil {
		return err
	}
	if len(click.Actions) != 1 {
		return errors.New("누른 버튼이 하나가 아님")
	}
	m := occurrence.FindStringSubmatch(click.Actions[0].Value)
	if m == nil {
		return errors.New("버튼 값이 <알림 지문>/<발생 번호>가 아님")
	}
	number, err := strconv.Atoi(m[2])
	if err != nil {
		return err
	}
	runrecord.Set(ctx, record.Span{"bot.ops_board.command": "vote"})
	return h.store(ctx, func(s *alert.Store) error {
		_, err := s.Vote(ctx, alert.Vote{Fingerprint: m[1], Number: number, Person: person(t.OnBehalfOf), Value: value}, time.Now())
		return err
	})
}

// person은 Slack 사용자마다 하나인 id다. 알림 저장소에 Slack 사용자 id를 두지 않는다.
func person(slackUser string) string {
	sum := sha256.Sum256([]byte("ops-board.person.v1\x00" + slackUser))
	return "person:" + hex.EncodeToString(sum[:16])
}
