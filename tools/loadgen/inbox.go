package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// tally는 중복 키 하나의 inbox 행 수다.
type tally struct {
	Rows   int // 거부한 행 포함
	Stored int
}

// counter는 source에서 prefix로 시작하는 키마다 행을 센다.
type counter func(ctx context.Context, source, prefix string) (map[string]tally, error)

type inboxDB struct{ conn *pgx.Conn }

// openInbox는 PGHOST 같은 libpq 환경 변수로 접속하고 inbox를 읽을 수 있는지 확인한다.
func openInbox(ctx context.Context) (*inboxDB, error) {
	c, err := pgx.ParseConfig("")
	if err != nil {
		return nil, fmt.Errorf("DB 설정: %w", err)
	}
	hosts := []string{c.Host}
	for _, f := range c.Fallbacks {
		hosts = append(hosts, f.Host)
	}
	for _, host := range hosts {
		if err := checkHost(host); err != nil {
			return nil, fmt.Errorf("PGHOST: %w", err)
		}
	}
	c.DefaultQueryExecMode = pgx.QueryExecModeExec // PgBouncer의 transaction 모드에서도 돈다
	conn, err := pgx.ConnectConfig(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("DB 접속: %w", err)
	}
	db := &inboxDB{conn}
	if _, err := db.count(ctx, "", "loadgen"); err != nil {
		db.close()
		return nil, err
	}
	return db, nil
}

func (db *inboxDB) close() { _ = db.conn.Close(context.Background()) }

func (db *inboxDB) count(ctx context.Context, source, prefix string) (map[string]tally, error) {
	rows, err := db.conn.Query(ctx, `SELECT dedupe_key, count(*), count(*) FILTER (WHERE state = 'stored')
FROM inbox WHERE source = $1 AND starts_with(dedupe_key, $2) GROUP BY dedupe_key`, source, prefix)
	if err != nil {
		return nil, fmt.Errorf("inbox 세기: %w", err)
	}
	found := map[string]tally{}
	var key string
	var t tally
	if _, err := pgx.ForEachRow(rows, []any{&key, &t.Rows, &t.Stored}, func() error { found[key] = t; return nil }); err != nil {
		return nil, fmt.Errorf("inbox 세기: %w", err)
	}
	return found, nil
}
