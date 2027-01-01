//go:build integration

// Package roles_test는 마이그레이션이 프로세스 역할에 준 권한을 확인한다. 표는 docs/design/db-roles.md.
// 워커와 전용 워커, 예산 API의 경로는 budget과 cmd/budget-api, 게시기의 경로는 publish의 통합 테스트가 그 역할로 접속해 확인한다.
package roles_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ai-workkit/bot-record/reconcile"
	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/gateway/daily"
	"github.com/ai-workkit/bot-runtime/inbox"
	"github.com/ai-workkit/bot-runtime/internal/testenv"
)

const (
	gatewayRole    = "bot_gateway"
	dispatcherRole = "bot_dispatcher"
	workerRole     = "bot_worker"
	publisherRole  = "bot_publisher"
	budgetRole     = "bot_budget_api"
	externalRole   = "bot_external_worker" // 표의 권한이 없다
	ontologyRole   = "bot_ontology_collector"
	sharedRole     = "bot_runtime" // 옮기는 동안 남는 옛 역할. 표와 함수의 권한이 없다
)

var roles = []string{gatewayRole, dispatcherRole, workerRole, publisherRole, budgetRole, externalRole, ontologyRole, sharedRole}

// tables는 public의 모든 표와 역할별 권한이다. 표를 더하면 여기에도 적어야 한다.
var tables = map[string]map[string]string{
	"inbox":             {gatewayRole: "INSERT", dispatcherRole: "SELECT", publisherRole: "SELECT", ontologyRole: "SELECT"},
	"inbox_dedupe":      {gatewayRole: "SELECT INSERT"},
	"inbox_cursor":      {dispatcherRole: "SELECT UPDATE(last_id)", ontologyRole: "SELECT UPDATE(last_id)"},
	"inbox_duplicate":   {gatewayRole: "SELECT INSERT UPDATE(count)"},
	"gateway_receipt":   {gatewayRole: "SELECT INSERT UPDATE(count)", dispatcherRole: "SELECT"},
	"slot":              {workerRole: "SELECT INSERT DELETE UPDATE(running,expires_at)"},
	"budget_day":        {workerRole: "SELECT INSERT UPDATE(bot_id,runs,tokens,cost_nano)", budgetRole: "SELECT INSERT UPDATE(bot_id,runs,tokens,cost_nano)"},
	"budget_run":        {workerRole: "SELECT INSERT UPDATE(day)", budgetRole: "SELECT INSERT UPDATE(day)"},
	"budget_call":       {workerRole: "SELECT INSERT UPDATE(tokens,cost_nano,settled)", budgetRole: "SELECT INSERT UPDATE(tokens,cost_nano,settled)"},
	"budget_notice":     {workerRole: "INSERT", budgetRole: "INSERT", publisherRole: "SELECT UPDATE(sent_at)"},
	"bot_block":         {dispatcherRole: "SELECT", workerRole: "SELECT INSERT", budgetRole: "SELECT INSERT", publisherRole: "SELECT"},
	"bot_cancel":        {},
	"claim_object":      {dispatcherRole: "SELECT DELETE INSERT(key,namespace,workflow_id) UPDATE(history_gone,check_at)"},
	"button_reply":      {gatewayRole: "INSERT", publisherRole: "SELECT DELETE"},
	"approval_document": {gatewayRole: "SELECT(proposal_id,requested_at,answered_at) UPDATE(answered_at,envelope,code)", publisherRole: "SELECT DELETE INSERT(proposal_id)"},
	"publication":       {publisherRole: "SELECT INSERT DELETE UPDATE(external_ref,sent_at)"},
}

// functions는 PUBLIC에서 거둔 함수와 그 함수를 실행하는 역할들, 부르는 식이다.
var functions = map[string]struct {
	roles []string
	call  string
}{
	"inbox_add_partition(date)":   {[]string{gatewayRole}, "inbox_add_partition(current_date)"},
	"inbox_expired_partitions()":  {[]string{gatewayRole}, "inbox_expired_partitions()"},
	"inbox_drop_partition(date)":  {[]string{gatewayRole}, "inbox_drop_partition(current_date - 40)"},
	"inbox_delete_expired_keys()": {[]string{gatewayRole}, "inbox_delete_expired_keys()"},
	"slot_renew(text,interval)":   {[]string{workerRole, externalRole}, "slot_renew('none', interval '1 second')"},
}

const privilegesSQL = `
SELECT c.relname, concat_ws(' ',
       CASE WHEN has_table_privilege($1, c.oid, 'SELECT') THEN 'SELECT' END,
       CASE WHEN has_table_privilege($1, c.oid, 'INSERT') THEN 'INSERT' END,
       CASE WHEN has_table_privilege($1, c.oid, 'UPDATE') THEN 'UPDATE' END,
       CASE WHEN has_table_privilege($1, c.oid, 'DELETE') THEN 'DELETE' END,
       CASE WHEN has_table_privilege($1, c.oid, 'TRUNCATE') THEN 'TRUNCATE' END,
       CASE WHEN has_table_privilege($1, c.oid, 'REFERENCES') THEN 'REFERENCES' END,
       CASE WHEN has_table_privilege($1, c.oid, 'TRIGGER') THEN 'TRIGGER' END,
       CASE WHEN has_table_privilege($1, c.oid, 'MAINTAIN') THEN 'MAINTAIN' END,
       (SELECT string_agg(p.name || '(' || p.columns || ')', ' ' ORDER BY p.name)
          FROM (SELECT v.name, string_agg(a.attname, ',' ORDER BY a.attnum) AS columns
                  FROM pg_attribute a, unnest(ARRAY['SELECT', 'INSERT', 'UPDATE', 'REFERENCES']) v (name)
                 WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
                   AND NOT has_table_privilege($1, c.oid, v.name) AND has_column_privilege($1, c.oid, a.attnum, v.name)
                 GROUP BY v.name) p))
  FROM pg_class c
 WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'm', 'f')`

func connect(t *testing.T, db string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return conn
}

func denied(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

// 역할마다 표와 함수의 권한이 적은 것과 정확히 같다. 파티션은 부모 표로만 쓰므로 권한이 없다.
func TestRoles_ExactPrivileges(t *testing.T) {
	owner := connect(t, testenv.Postgres(t, "../../migrations"))
	if _, err := owner.Exec(t.Context(), "SELECT inbox_add_partition(current_date)"); err != nil {
		t.Fatal(err)
	}
	for _, role := range roles {
		rows, err := owner.Query(t.Context(), privilegesSQL, role)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		var table, privileges string
		if _, err := pgx.ForEachRow(rows, []any{&table, &privileges}, func() error {
			got[table] = privileges
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		partitions := 0
		for table, privileges := range got {
			want, listed := tables[table]
			if strings.HasPrefix(table, "inbox_2") {
				partitions, listed = partitions+1, true
			}
			if !listed {
				t.Errorf("권한 표에 없는 표: %s", table)
			}
			if privileges != want[role] {
				t.Errorf("%s의 %s 권한 %q, 기대값 %q", role, table, privileges, want[role])
			}
		}
		if len(got) != len(tables)+partitions || partitions == 0 {
			t.Errorf("표 %d개, 파티션 %d개, 권한 표의 표 %d개", len(got), partitions, len(tables))
		}

		var executable []string
		var schema bool
		var member int
		if err := owner.QueryRow(t.Context(), `
SELECT ARRAY(SELECT oid::regprocedure::text FROM pg_proc
              WHERE pronamespace = 'public'::regnamespace AND prosecdef AND has_function_privilege($1, oid, 'EXECUTE')),
       has_schema_privilege($1, 'public', 'CREATE'),
       (SELECT count(*) FROM pg_auth_members WHERE member = to_regrole($1))`, role).Scan(&executable, &schema, &member); err != nil {
			t.Fatal(err)
		}
		var want []string
		for name, f := range functions {
			if slices.Contains(f.roles, role) {
				want = append(want, name)
			}
		}
		slices.Sort(want)
		slices.Sort(executable)
		if !slices.Equal(executable, want) || schema || member != 0 {
			t.Errorf("%s의 함수 %v(기대값 %v), 스키마 CREATE %v, 소속 역할 %d개", role, executable, want, schema, member)
		}
	}
}

// 주지 않은 문장은 그 역할로 접속해 실행해도 거부된다. 표 삭제와 스키마 변경, 다른 프로세스의 표가 포함된다.
func TestRoles_Denied(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	owner := connect(t, db)
	columns := map[string][]string{}
	for table := range tables {
		rows, err := owner.Query(t.Context(), `SELECT attname FROM pg_attribute
			WHERE attrelid = $1::regclass AND attnum > 0 AND NOT attisdropped`, table)
		if err != nil {
			t.Fatal(err)
		}
		if columns[table], err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range roles {
		conn := connect(t, testenv.As(t, db, role))
		refuse := func(sql string) {
			t.Helper()
			if _, err := conn.Exec(t.Context(), sql); !denied(err) {
				t.Errorf("%s의 %q 오류 %v, 기대값은 권한 없음", role, sql, err)
			}
		}
		for _, table := range slices.Sorted(maps.Keys(tables)) {
			granted := strings.Fields(tables[table][role])
			has := func(privilege string) bool { return slices.Contains(granted, privilege) }
			only := map[string]string{} // 열 단위 권한의 열
			for _, p := range granted {
				if name, list, ok := strings.Cut(p, "("); ok {
					only[name] = "," + strings.TrimSuffix(list, ")") + ","
				}
			}
			for privilege, sql := range map[string]string{
				"SELECT": "SELECT FROM %s", "INSERT": "INSERT INTO %s DEFAULT VALUES", "DELETE": "DELETE FROM %s",
			} {
				if !has(privilege) && only[privilege] == "" {
					refuse(fmt.Sprintf(sql, table))
				}
			}
			for _, column := range columns[table] {
				for privilege, sql := range map[string]string{
					"UPDATE": "UPDATE %s SET %s = DEFAULT", "SELECT": "SELECT %[2]s FROM %[1]s", "INSERT": "INSERT INTO %s (%s) VALUES (DEFAULT)",
				} {
					if !has(privilege) && !strings.Contains(only[privilege], ","+column+",") {
						refuse(fmt.Sprintf(sql, table, column))
					}
				}
			}
			for _, sql := range []string{"TRUNCATE %s", "DROP TABLE %s CASCADE", "ALTER TABLE %s ADD COLUMN added integer"} {
				refuse(fmt.Sprintf(sql, table))
			}
		}
		refuse("CREATE TABLE added (id integer)")
		refuse("CREATE SCHEMA added")
		refuse("ALTER FUNCTION slot_renew(text, interval) SECURITY INVOKER")
		for _, f := range functions {
			if !slices.Contains(f.roles, role) {
				refuse("SELECT " + f.call)
			}
		}
	}
}

// 관문의 역할로 넣기, 중복, 파티션 만들기, 정리, 수신 수 저장이 모두 된다.
func TestRoles_Gateway(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	owner := connect(t, db)
	store, err := inbox.Open(t.Context(), testenv.As(t, db, gatewayRole))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, want := range []inbox.Result{inbox.Stored, inbox.Duplicate, inbox.Duplicate} { // 셋째는 중복 수를 고친다
		if got, err := store.Put(t.Context(), received("k")); err != nil || got != want {
			t.Fatalf("Put = %q, %v. 기대값 %q", got, err, want)
		}
	}
	old := time.Now().UTC().AddDate(0, 0, -40)
	if _, err := owner.Exec(t.Context(), fmt.Sprintf("CREATE TABLE inbox_%s PARTITION OF inbox FOR VALUES FROM ('%s 00:00:00+00') TO ('%s 00:00:00+00')",
		old.Format("20060102"), old.Format(time.DateOnly), old.AddDate(0, 0, 1).Format(time.DateOnly))); err != nil {
		t.Fatal(err)
	}
	if done, err := store.Clean(t.Context(), slog.New(slog.DiscardHandler)); err != nil || len(done.Dropped) != 1 {
		t.Errorf("정리 %+v, %v", done, err)
	}

	conn := connect(t, testenv.As(t, db, gatewayRole))
	counter := daily.NewCounter()
	for range 2 { // 둘째는 같은 행의 수를 고친다
		counter.Add(time.Now(), "github", daily.Result("stored"))
		if err := counter.Flush(t.Context(), conn); err != nil {
			t.Fatal(err)
		}
	}
}

// 디스패처의 역할로 읽고 커서를 옮기며 차단 목록과 수신 수를 읽는다.
func TestRoles_Dispatcher(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	owner := connect(t, db)
	gateway, err := inbox.Open(t.Context(), testenv.As(t, db, gatewayRole))
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()
	if got, err := gateway.Put(t.Context(), received("k")); err != nil || got != inbox.Stored {
		t.Fatalf("Put = %q, %v", got, err)
	}
	role := testenv.As(t, db, dispatcherRole)
	store, err := inbox.Open(t.Context(), role)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	after, err := store.Cursor(t.Context(), inbox.ConsumerDispatcher)
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.Read(t.Context(), after, 10)
	if err != nil || len(page.Rows) != 1 {
		t.Fatalf("읽기 %+v, %v", page, err)
	}
	if err := store.Advance(t.Context(), inbox.ConsumerDispatcher, page); err != nil {
		t.Fatal(err)
	}
	blocks, err := dispatch.OpenBlocks(t.Context(), role, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer blocks.Close()

	day, err := reconcile.ParseDay(time.Now().UTC().Format(time.DateOnly))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(t.Context(), "INSERT INTO gateway_receipt VALUES ($1::date, 'github', 'stored', 'p', 1)", day.Label); err != nil {
		t.Fatal(err)
	}
	if calls, err := (daily.Calls{DB: connect(t, role)}).CountCalls(t.Context(), day); err != nil || len(calls) != 1 {
		t.Errorf("수신 수 %v, %v", calls, err)
	}
}

// 온톨로지 수집기의 역할로 docs/design/tasks/rt-inbox.md 「Go를 쓰지 않는 소비자」의 순서가 되고, 자기 커서만 옮긴다.
func TestRoles_OntologyCollector(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	gateway, err := inbox.Open(t.Context(), testenv.As(t, db, gatewayRole))
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()
	for _, key := range []string{"k1", "k2"} {
		if got, err := gateway.Put(t.Context(), received(key)); err != nil || got != inbox.Stored {
			t.Fatalf("Put = %q, %v", got, err)
		}
	}
	conn := connect(t, testenv.As(t, db, ontologyRole))
	var bound int64
	if err := conn.QueryRow(t.Context(), `SELECT max(id) FROM (SELECT id FROM inbox
		WHERE id > (SELECT last_id FROM inbox_cursor WHERE consumer = 'ontology') ORDER BY id LIMIT 10) ids`).Scan(&bound); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(), "SET LOCAL lock_timeout = '1s'; SELECT pg_advisory_xact_lock(1768841839, 1)"); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.Query(t.Context(), "SELECT * FROM inbox WHERE id <= $1 AND state = 'stored' ORDER BY id", bound)
	if err != nil {
		t.Fatal(err)
	}
	if events, err := pgx.CollectRows(rows, pgx.RowToMap); err != nil || len(events) != 2 {
		t.Fatalf("읽은 이벤트 %v, %v", events, err)
	}
	cursors := func() string {
		t.Helper()
		var got string
		if err := conn.QueryRow(t.Context(), "SELECT string_agg(consumer || ' ' || last_id, ', ' ORDER BY consumer) FROM inbox_cursor").Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	// 조건이 없는 UPDATE도 디스패처의 행에서 막혀 모두 되돌아간다.
	for _, sql := range []string{
		"UPDATE inbox_cursor SET last_id = $1 WHERE consumer = 'dispatcher'",
		"UPDATE inbox_cursor SET last_id = $1 WHERE consumer <> 'ontology'",
		"UPDATE inbox_cursor SET last_id = $1",
	} {
		if _, err := conn.Exec(t.Context(), sql, bound); !denied(err) {
			t.Errorf("%q 오류 %v, 기대값은 권한 없음", sql, err)
		}
	}
	if got := cursors(); got != "dispatcher 0, ontology 0" {
		t.Errorf("거부한 뒤의 커서 %q", got)
	}
	if _, err := conn.Exec(t.Context(), "UPDATE inbox_cursor SET last_id = $1 WHERE consumer = 'ontology'", bound); err != nil {
		t.Fatal(err)
	}
	if got, want := cursors(), fmt.Sprintf("dispatcher 0, ontology %d", bound); got != want {
		t.Errorf("옮긴 뒤의 커서 %q, 기대값 %q", got, want)
	}
	// 역행과 저장된 적 없는 id는 이 역할에서도 거부된다.
	for _, last := range []int64{0, bound + 1} {
		var pgErr *pgconn.PgError
		if _, err := conn.Exec(t.Context(), "UPDATE inbox_cursor SET last_id = $1 WHERE consumer = 'ontology'", last); !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Errorf("커서 %d의 오류 %v", last, err)
		}
	}
	// 나중에 더한 소비자의 커서도 옮기지 못한다. 트리거가 걸리는 것은 이 역할뿐이라 디스패처는 그대로다.
	if _, err := connect(t, db).Exec(t.Context(), "INSERT INTO inbox_cursor VALUES ('later', 0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(), "UPDATE inbox_cursor SET last_id = $1 WHERE consumer = 'later'", bound); !denied(err) {
		t.Errorf("새 소비자의 커서 오류 %v, 기대값은 권한 없음", err)
	}
	if tag, err := connect(t, testenv.As(t, db, dispatcherRole)).Exec(t.Context(), "UPDATE inbox_cursor SET last_id = $1", bound); err != nil || tag.RowsAffected() != 3 {
		t.Errorf("디스패처의 %s, %v", tag, err)
	}
}

func received(key string) event.Received {
	return event.Received{Source: "github", DedupeKey: key, Tenant: "example-org", Type: "ping", Body: []byte(`{}`)}
}
