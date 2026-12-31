// Package reply는 승인 버튼을 누른 결과를 관문에서 게시기로 넘기는 button_reply 표다.
// 계약: docs/design/tasks/rt-slack-interact.md 「누른 사람에게 보이는 결과」
package reply

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BaseURL은 response_url의 앞부분이다. 게시기는 이 주소 밖으로 보내지 않는다.
const BaseURL = "https://hooks.slack.com/actions/"

// 질의, 사용자 정보, 포트, `..`, 퍼센트 인코딩이 든 주소는 맞지 않는다. 표의 CHECK와 같다.
var urlRE = regexp.MustCompile(`^https://hooks\.slack\.com/actions/[A-Za-z0-9_/-]+$`)

// CheckURL은 Slack의 버튼 응답 주소인지 본다. 주소를 아는 쪽은 글을 올릴 수 있어 오류에 넣지 않는다.
func CheckURL(url string) error {
	if !urlRE.MatchString(url) {
		return errors.New("reply: response_url이 " + BaseURL + "의 주소가 아님")
	}
	return nil
}

// Reply는 버튼 한 번의 결과다. Outcome부터는 승인 게이트의 답이고, 답을 받지 못했으면 모두 빈 값이다.
type Reply struct {
	URL                 string
	Outcome, Code       string
	Approvals, Required int
}

// ErrRetry를 감싼 오류는 보내지 못한 것이 확실하고 다시 보낼 수 있는 실패다.
var ErrRetry = errors.New("다시 보낼 수 있음")

// Store는 button_reply 표다.
type Store struct{ pool *pgxpool.Pool }

// Open은 연결 풀을 열고 표가 있는지 확인한다. 관문은 표를 읽을 수 없어 이름만 본다.
func Open(ctx context.Context, connString string) (*Store, error) {
	pool, err := pgxpool.New(ctx, connString)
	if err != nil {
		return nil, fmt.Errorf("reply: 연결 설정: %w", err)
	}
	var migrated bool
	err = pool.QueryRow(ctx, "SELECT to_regclass('button_reply') IS NOT NULL").Scan(&migrated)
	if err == nil && !migrated {
		err = errors.New("마이그레이션이 적용되지 않음")
	}
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("reply: button_reply 확인: %w", err)
	}
	return &Store{pool}, nil
}

// Close는 연결 풀을 닫는다.
func (s *Store) Close() { s.pool.Close() }

// Put은 보낼 결과 하나를 넣는다.
func (s *Store) Put(ctx context.Context, r Reply) error {
	if err := CheckURL(r.URL); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, "INSERT INTO button_reply (response_url, outcome, code, approvals, required) VALUES ($1, $2, $3, $4, $5)",
		r.URL, r.Outcome, r.Code, r.Approvals, r.Required)
	if err != nil {
		return fmt.Errorf("reply: 결과 저장: %w", err)
	}
	return nil
}

// Send는 남은 결과를 오래된 것부터 send로 보내고 지운다. 여러 프로세스가 함께 불러도 하나는 한 번만 보낸다.
// send가 ErrRetry를 돌려준 것은 남겨 다음 호출에서 다시 보내고, 다른 오류면 지운다. 주소가 만료된 행은 보내지 않고 지운다.
func (s *Store) Send(ctx context.Context, send func(context.Context, Reply) error) error {
	var errs []error
	// response_url은 누른 때부터 30분 동안 쓸 수 있다.
	expired, err := s.pool.Exec(ctx, "DELETE FROM button_reply WHERE created_at < now() - interval '30 minutes'")
	if err != nil {
		return fmt.Errorf("reply: 만료된 결과 정리: %w", err)
	}
	if n := expired.RowsAffected(); n > 0 {
		errs = append(errs, fmt.Errorf("reply: 보내지 못하고 만료된 결과 %d개", n))
	}
	rows, err := s.pool.Query(ctx, "SELECT id FROM button_reply ORDER BY id LIMIT 100")
	if err != nil {
		return fmt.Errorf("reply: 보낼 결과: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return fmt.Errorf("reply: 보낼 결과: %w", err)
	}
	for _, id := range ids {
		if err := s.sendOne(ctx, id, send); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// sendOne은 행을 지운 트랜잭션 안에서 보낸다. 다른 프로세스는 지운 행을 기다렸다가 없는 것을 보고 넘어간다.
func (s *Store) sendOne(ctx context.Context, id int64, send func(context.Context, Reply) error) error {
	var sent error
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var r Reply
		err := tx.QueryRow(ctx, "DELETE FROM button_reply WHERE id = $1 RETURNING response_url, outcome, code, approvals, required", id).
			Scan(&r.URL, &r.Outcome, &r.Code, &r.Approvals, &r.Required)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		sent = send(ctx, r)
		if errors.Is(sent, ErrRetry) {
			return sent
		}
		return nil
	})
	if err != nil && !errors.Is(err, ErrRetry) {
		sent = errors.Join(sent, err)
	}
	if sent != nil {
		return fmt.Errorf("reply: 결과 %d: %w", id, sent)
	}
	return nil
}
