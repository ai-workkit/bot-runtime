// Package document는 게시기가 실행할 승인 문서를 관문에서 게시기로 넘기는 approval_document 표다.
// 계약: docs/design/tasks/rt-publish.md 「승인 문서를 받는 길」
package document

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotReady를 감싼 오류는 아직 답이 정해지지 않은 것이다. 다음에 다시 읽는다.
var ErrNotReady = errors.New("승인 문서가 아직 없음")

// Answer는 승인 게이트의 답이다. 문서나 문서가 나오지 않을 이유 가운데 하나만 있다.
type Answer struct {
	Envelope []byte
	Code     string
}

// Store는 approval_document 표다.
type Store struct{ pool *pgxpool.Pool }

// Open은 연결 풀을 열고 표가 있는지 확인한다. 관문은 표를 다 읽을 수 없어 이름만 본다.
func Open(ctx context.Context, connString string) (*Store, error) {
	pool, err := pgxpool.New(ctx, connString)
	if err != nil {
		return nil, fmt.Errorf("document: 연결 설정: %w", err)
	}
	var migrated bool
	err = pool.QueryRow(ctx, "SELECT to_regclass('approval_document') IS NOT NULL").Scan(&migrated)
	if err == nil && !migrated {
		err = errors.New("마이그레이션이 적용되지 않음")
	}
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("document: approval_document 확인: %w", err)
	}
	return &Store{pool}, nil
}

// Close는 연결 풀을 닫는다.
func (s *Store) Close() { s.pool.Close() }

// Request는 제안의 승인 문서를 부탁한다. 이미 부탁했으면 아무것도 바꾸지 않는다. 게시기가 부른다.
func (s *Store) Request(ctx context.Context, proposalID string) error {
	if _, err := s.pool.Exec(ctx, "INSERT INTO approval_document (proposal_id) VALUES ($1) ON CONFLICT DO NOTHING", proposalID); err != nil {
		return fmt.Errorf("document: 승인 문서 부탁: %w", err)
	}
	return nil
}

// Read는 관문이 채운 답을 읽는다. 아직 없으면 ErrNotReady다. 게시기가 부른다.
func (s *Store) Read(ctx context.Context, proposalID string) (Answer, error) {
	var a Answer
	err := s.pool.QueryRow(ctx, "SELECT envelope, coalesce(code, '') FROM approval_document WHERE proposal_id = $1 AND answered_at IS NOT NULL", proposalID).
		Scan(&a.Envelope, &a.Code)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Answer{}, ErrNotReady
	case err != nil:
		return Answer{}, fmt.Errorf("document: 승인 문서 읽기: %w", err)
	}
	return a, nil
}

// Clean은 한 시간이 지난 행을 지운다. 게시기의 승인 문서는 승인 뒤 30분 안에 만료되고, 부탁은 승인 뒤에만 한다. 게시기가 부른다.
func (s *Store) Clean(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, "DELETE FROM approval_document WHERE requested_at < now() - interval '1 hour'"); err != nil {
		return fmt.Errorf("document: 지난 승인 문서 정리: %w", err)
	}
	return nil
}

// Fill은 답이 없는 부탁을 오래된 것부터 fetch로 채운다. fetch가 ErrNotReady를 돌려준 것은 다음에 다시 읽는다.
// 여러 프로세스가 함께 불러도 먼저 채운 답이 남는다. 관문이 부른다.
func (s *Store) Fill(ctx context.Context, fetch func(ctx context.Context, proposalID string) (Answer, error)) error {
	rows, err := s.pool.Query(ctx, "SELECT proposal_id FROM approval_document WHERE answered_at IS NULL ORDER BY requested_at LIMIT 100")
	if err != nil {
		return fmt.Errorf("document: 부탁받은 승인 문서: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("document: 부탁받은 승인 문서: %w", err)
	}
	var errs []error
	for _, id := range ids {
		a, err := fetch(ctx, id)
		if errors.Is(err, ErrNotReady) {
			continue
		}
		if err == nil {
			_, err = s.pool.Exec(ctx, "UPDATE approval_document SET answered_at = now(), envelope = $2, code = nullif($3, '') WHERE proposal_id = $1 AND answered_at IS NULL",
				id, a.Envelope, a.Code)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("document: 제안 %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}
