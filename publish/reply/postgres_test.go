//go:build integration

package reply

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ai-workkit/bot-runtime/internal/testenv"
)

func open(t *testing.T, db, role string) *Store {
	t.Helper()
	s, err := Open(t.Context(), testenv.As(t, db, role))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func owner(t *testing.T, db string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func TestStore(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	gateway, publisher, conn := open(t, db, "bot_gateway"), open(t, db, "bot_publisher"), owner(t, db)
	put := func(code string) Reply {
		t.Helper()
		r := Reply{"https://hooks.slack.com/actions/T0/1/" + code, "refused", code, 1, 2}
		if err := gateway.Put(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	var got []Reply
	send := func(results map[string]error) error {
		t.Helper()
		got = nil
		return publisher.Send(t.Context(), func(_ context.Context, r Reply) error { got = append(got, r); return results[r.Code] })
	}
	wait, lost := fmt.Errorf("%w: 속도 제한", ErrRetry), errors.New("결과를 모름")
	first, second, third := put("first"), put("second"), put("third")
	if err := send(map[string]error{"first": wait, "second": lost}); !errors.Is(err, ErrRetry) || !errors.Is(err, lost) {
		t.Errorf("오류 %v", err)
	}
	if want := []Reply{first, second, third}; !reflect.DeepEqual(got, want) {
		t.Errorf("보낸 결과 %+v, 기대값 %+v", got, want)
	}
	// 다시 보낼 수 있는 것만 남는다. 결과를 모르는 것을 다시 보내면 같은 글이 두 번 보일 수 있다.
	if err := send(nil); err != nil || !reflect.DeepEqual(got, []Reply{first}) {
		t.Errorf("다시 보낸 결과 %+v, 오류 %v", got, err)
	}
	if err := send(nil); err != nil || len(got) != 0 {
		t.Errorf("이미 보낸 결과 %+v, 오류 %v", got, err)
	}

	put("old")
	if _, err := conn.Exec(t.Context(), "UPDATE button_reply SET created_at = now() - interval '31 minutes'"); err != nil {
		t.Fatal(err)
	}
	fresh := put("fresh")
	if err := send(nil); err == nil || !strings.Contains(err.Error(), "만료된 결과 1개") || !reflect.DeepEqual(got, []Reply{fresh}) {
		t.Errorf("만료된 주소로 보냄: %+v, 오류 %v", got, err)
	}
	var left int
	if err := conn.QueryRow(t.Context(), "SELECT count(*) FROM button_reply").Scan(&left); err != nil || left != 0 {
		t.Errorf("남은 행 %d개, 오류 %v", left, err)
	}
}

// 게시기가 여럿이어도 결과 하나는 한 번만 보낸다.
func TestStore_OneSends(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	gateway, publisher := open(t, db, "bot_gateway"), open(t, db, "bot_publisher")
	for i := range 20 {
		if err := gateway.Put(t.Context(), Reply{URL: fmt.Sprintf("https://hooks.slack.com/actions/T0/%d/a", i)}); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	sent := map[string]int{}
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			if err := publisher.Send(t.Context(), func(_ context.Context, r Reply) error {
				mu.Lock()
				defer mu.Unlock()
				sent[r.URL]++
				return nil
			}); err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	for url, n := range sent {
		if n != 1 {
			t.Errorf("%s: %d번 보냄", url, n)
		}
	}
	if len(sent) != 20 {
		t.Errorf("보낸 결과 %d개", len(sent))
	}
}

// 관문의 코드를 거치지 않은 행도 Slack 밖의 주소를 담지 못한다.
func TestStore_URL(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	gateway, conn := open(t, db, "bot_gateway"), owner(t, db)
	for _, url := range badURLs {
		if err := gateway.Put(t.Context(), Reply{URL: url}); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: 저장 오류 %v", url, err)
		}
		if _, err := conn.Exec(t.Context(), "INSERT INTO button_reply (response_url, outcome, code, approvals, required) VALUES ($1, '', '', 0, 0)", url); err == nil {
			t.Errorf("%q: 표가 받음", url)
		}
	}
}

func TestOpen_WithoutTable(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	if _, err := owner(t, db).Exec(t.Context(), "DROP TABLE button_reply"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), db); err == nil || !strings.Contains(err.Error(), "마이그레이션") {
		t.Errorf("오류 %v", err)
	}
}
