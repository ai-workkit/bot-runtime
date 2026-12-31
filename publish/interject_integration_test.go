//go:build integration

package publish

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ai-workkit/bot-runtime/internal/testenv"
)

// 게시기 둘이 봇 셋의 글을 함께 올려도 방의 합산 상한을 넘지 않는다. 게시기의 DB 권한만으로 돈다.
func TestOnce_InterjectLimit(t *testing.T) {
	db := testenv.Postgres(t, "../migrations")
	role := testenv.As(t, db, "bot_publisher")
	replicas := []*Once{openOnce(t, role), openOnce(t, role)}
	const limit = 5
	at := func(i int) claim {
		return claim{key: fmt.Sprintf("output:%d", i), botID: fmt.Sprintf("bot-%d", i%3+1)}
	}
	var won, refused atomic.Int32
	var mu sync.Mutex
	var taken []claim
	var wait sync.WaitGroup
	for i := range 40 {
		wait.Go(func() {
			_, fresh, err := replicas[i%2].Interject(t.Context(), at(i), "C0ROOM", limit)
			switch {
			case fresh && err == nil:
				won.Add(1)
				mu.Lock()
				taken = append(taken, at(i))
				mu.Unlock()
			case !fresh:
				wantLimit(t, err)
				refused.Add(1)
			}
		})
	}
	wait.Wait()
	if won.Load() != limit || refused.Load() != 40-limit {
		t.Fatalf("차지 %d번, 거부 %d번", won.Load(), refused.Load())
	}
	o := replicas[0]
	free := func(what string, want bool) {
		t.Helper()
		c := claim{key: "output:" + what, botID: "bot-1"}
		_, fresh, err := o.Interject(t.Context(), c, "C0ROOM", limit)
		if fresh != want {
			t.Errorf("%s: 차지 %v, 오류 %v", what, fresh, err)
		}
		if !want {
			wantLimit(t, err)
		}
	}

	// 올린 글은 세고, 다시 부르면 상한과 관계없이 그 id를 준다. 돌려놓은 글은 세지 않는다.
	if err := o.Sent(t.Context(), taken[0], "C0ROOM/1.000001"); err != nil {
		t.Fatal(err)
	}
	if ref, fresh, err := o.Interject(t.Context(), taken[0], "C0ROOM", limit); ref != "C0ROOM/1.000001" || fresh || err != nil {
		t.Errorf("이미 올린 글: %q %v %v", ref, fresh, err)
	}
	free("올린 뒤", false)
	if err := o.Release(t.Context(), taken[1]); err != nil {
		t.Fatal(err)
	}
	free("돌려놓은 뒤", true)
	free("다시 찬 뒤", false)

	// 다른 방, 부른 답, 어제의 글은 이 방의 오늘 수와 관계없다.
	if _, fresh, err := o.Interject(t.Context(), claim{key: "output:other", botID: "bot-1"}, "C0OTHER", 1); !fresh || err != nil {
		t.Errorf("다른 방: %v", err)
	}
	if _, fresh, err := o.Claim(t.Context(), claim{key: "output:called", botID: "bot-1"}); !fresh || err != nil {
		t.Errorf("부른 답: %v", err)
	}
	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(t.Context()) }()
	var today bool
	if err := conn.QueryRow(t.Context(), `SELECT bool_and(interject_day = (now() AT TIME ZONE 'UTC')::date) FROM publication WHERE interject_room = 'C0ROOM'`).Scan(&today); err != nil || !today {
		t.Errorf("오늘(UTC)로 적지 않음: %v", err)
	}
	if _, err := conn.Exec(t.Context(), "UPDATE publication SET interject_day = interject_day - 1 WHERE interject_room = 'C0ROOM'"); err != nil {
		t.Fatal(err)
	}
	free("다음 날", true)
}
