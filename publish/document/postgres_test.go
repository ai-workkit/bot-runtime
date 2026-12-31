//go:build integration

package document

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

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

// 게시기가 부탁한 것만 관문이 채우고, 채운 답은 바뀌지 않는다. 답이 정해지지 않은 부탁은 남는다.
func TestStore(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	gateway, publisher := open(t, db, "bot_gateway"), open(t, db, "bot_publisher")
	ctx := t.Context()
	for _, id := range []string{"p-1", "p-2", "p-3", "p-4", "p-1"} {
		if err := publisher.Request(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	lost := errors.New("승인 게이트가 답하지 않음")
	var asked []string
	fetch := func(_ context.Context, id string) (Answer, error) {
		asked = append(asked, id)
		switch id {
		case "p-1":
			return Answer{Envelope: []byte(`{"v":2}`)}, nil
		case "p-2":
			return Answer{Code: "expired"}, nil
		case "p-3":
			return Answer{}, ErrNotReady
		}
		return Answer{}, lost
	}
	if err := gateway.Fill(ctx, fetch); !errors.Is(err, lost) || errors.Is(err, ErrNotReady) {
		t.Errorf("오류 %v", err)
	}
	if want := []string{"p-1", "p-2", "p-3", "p-4"}; !slices.Equal(asked, want) {
		t.Errorf("읽은 제안 %v", asked)
	}
	for id, want := range map[string]Answer{"p-1": {Envelope: []byte(`{"v":2}`)}, "p-2": {Code: "expired"}} {
		if got, err := publisher.Read(ctx, id); err != nil || string(got.Envelope) != string(want.Envelope) || got.Code != want.Code {
			t.Errorf("%s: %+v, %v", id, got, err)
		}
	}
	for _, id := range []string{"p-3", "p-4", "부탁하지 않음"} {
		if _, err := publisher.Read(ctx, id); !errors.Is(err, ErrNotReady) {
			t.Errorf("%s: %v", id, err)
		}
	}
	asked = nil
	if err := gateway.Fill(ctx, func(_ context.Context, id string) (Answer, error) {
		asked = append(asked, id)
		return Answer{Code: "late"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := publisher.Read(ctx, "p-1"); !slices.Equal(asked, []string{"p-3", "p-4"}) || err != nil || string(got.Envelope) != `{"v":2}` {
		t.Errorf("다시 읽은 제안 %v, 답 %+v, %v", asked, got, err)
	}

	// 읽는 사이 다른 관문이 먼저 채우면 그 답이 남는다.
	if err := publisher.Request(ctx, "p-5"); err != nil {
		t.Fatal(err)
	}
	if err := gateway.Fill(ctx, func(context.Context, string) (Answer, error) {
		return Answer{Code: "second"}, gateway.Fill(ctx, func(context.Context, string) (Answer, error) { return Answer{Code: "first"}, nil })
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := publisher.Read(ctx, "p-5"); err != nil || got.Code != "first" {
		t.Errorf("답 %+v, %v", got, err)
	}

	owner, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close(context.WithoutCancel(ctx)) }()
	if _, err := owner.Exec(ctx, "UPDATE approval_document SET requested_at = now() - interval '61 minutes' WHERE proposal_id = 'p-1'"); err != nil {
		t.Fatal(err)
	}
	if err := publisher.Clean(ctx); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := owner.QueryRow(ctx, "SELECT count(*) FROM approval_document").Scan(&left); err != nil || left != 4 {
		t.Errorf("남은 행 %d개, %v", left, err)
	}
}

// 관문은 문서를 다시 읽거나 부탁을 만들지 못하고, 게시기는 문서를 써넣지 못한다.
func TestStore_Roles(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	gateway, publisher := open(t, db, "bot_gateway"), open(t, db, "bot_publisher")
	denied := func(s *Store, sql string) {
		t.Helper()
		_, err := s.pool.Exec(t.Context(), sql)
		if pg, ok := errors.AsType[*pgconn.PgError](err); !ok || pg.Code != "42501" {
			t.Errorf("%s: %v", sql, err)
		}
	}
	denied(gateway, "SELECT envelope FROM approval_document")
	denied(gateway, "INSERT INTO approval_document (proposal_id) VALUES ('p-1')")
	denied(gateway, "DELETE FROM approval_document")
	denied(gateway, "UPDATE approval_document SET proposal_id = 'p-1'")
	denied(publisher, "INSERT INTO approval_document (proposal_id, answered_at, envelope) VALUES ('p-1', now(), 'x')")
	denied(publisher, "UPDATE approval_document SET envelope = 'x'")

	for _, id := range []string{"", "../v1/interactions", "a/b", "a?b", "p-1\n", strings.Repeat("a", 129)} { // 관문이 요청 경로에 넣는다
		if err := publisher.Request(t.Context(), id); err == nil {
			t.Errorf("%q: 표가 받음", id)
		}
	}
	if err := publisher.Request(t.Context(), "p-1"); err != nil {
		t.Fatal(err)
	}
	for name, a := range map[string]Answer{
		"둘 다": {[]byte("x"), "expired"}, "둘 다 없음": {}, "상한을 넘은 문서": {Envelope: make([]byte, 16385)}, "코드의 형식": {Code: "비밀 본문"},
	} {
		if err := gateway.Fill(t.Context(), func(context.Context, string) (Answer, error) { return a, nil }); err == nil {
			t.Errorf("%s: 표가 받음", name)
		}
	}
}

func TestOpen_WithoutTable(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	owner, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close(context.Background()) }()
	if _, err := owner.Exec(t.Context(), "DROP TABLE approval_document"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), db); err == nil || !strings.Contains(err.Error(), "마이그레이션") {
		t.Errorf("오류 %v", err)
	}
}
