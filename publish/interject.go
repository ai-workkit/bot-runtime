package publish

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/ai-workkit/bot-runtime/task"
)

// limitError는 방의 끼어들기 상한 때문에 올리지 않은 글이다. 하루가 지나도 같은 글은 다시 올리지 않는다.
type limitError struct {
	room  string
	limit int // 0이면 끼어들기를 허용하지 않은 방
}

func (e *limitError) Error() string {
	if e.limit == 0 {
		return fmt.Sprintf("publish: 방 %s는 끼어들기를 허용하지 않음", e.room)
	}
	return fmt.Sprintf("publish: 방 %s의 오늘 끼어들기 상한 %d개에 닿음", e.room, e.limit)
}

// claimOutput은 답의 자리를 차지한다. 부르지 않은 방에 올리는 글이면 그 방의 모든 봇을 합친 하루 상한도 본다.
func (p *Publisher) claimOutput(t task.Task) func(context.Context, claim) (string, bool, error) {
	if t.Trigger != task.TriggerInterject || t.ReplyTo.Kind != "slack" {
		return p.Once.Claim
	}
	room := t.ReplyTo.Channel
	limit, limited := p.Index.InterjectLimit(room)
	if !limited {
		return p.Once.Claim
	}
	return func(ctx context.Context, c claim) (string, bool, error) { return p.Once.Interject(ctx, c, room, limit) }
}

// Interject는 room에 오늘(UTC) 남은 자리가 있을 때만 c를 차지한다. 이미 차지한 c는 세지 않고 Claim과 같은 답을 준다.
// 올린 글, 보내는 중인 글, 올라갔는지 모르는 글을 센다. Release로 돌려놓은 글은 세지 않는다.
func (o *Once) Interject(ctx context.Context, c claim, room string, limit int) (ref string, fresh bool, err error) {
	var inserted int64
	err = pgx.BeginTxFunc(ctx, o.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// 잠근 뒤의 문장이 앞 게시가 넣은 행을 본다. 한 문장으로 합치면 기다리기 전의 수를 센다.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('interject:' || $1, 0))", room); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
WITH today AS MATERIALIZED (SELECT (clock_timestamp() AT TIME ZONE 'UTC')::date AS day)
INSERT INTO publication (key, bot_id, interject_room, interject_day)
SELECT $1, $2, $3, day FROM today
 WHERE (SELECT count(*) FROM publication p WHERE p.interject_room = $3 AND p.interject_day = day) < $4
ON CONFLICT DO NOTHING`, c.key, c.botID, room, limit)
		inserted = tag.RowsAffected()
		return err
	})
	if err != nil {
		return "", false, fmt.Errorf("publish: 끼어들기 차지: %w", err)
	}
	if inserted == 1 {
		return "", true, nil
	}
	ref, found, err := o.taken(ctx, c)
	if err == nil && !found {
		err = &limitError{room, limit}
	}
	return ref, false, err
}
