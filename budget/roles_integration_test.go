//go:build integration

package budget

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/internal/testenv"
)

// 워커의 역할로 자리를 얻어 갱신하고 반납하며, 실행을 세고 정산한다.
func TestRoles_Worker(t *testing.T) {
	owner := testenv.Postgres(t, migrations)
	db := testenv.As(t, owner, "bot_worker")

	slots := openSlots(t, db, time.Minute, 10, map[string]int{"a": 1})
	for range 2 { // 둘째는 가진 자리의 행을 고친다
		if granted, err := slots.acquire(t.Context(), "a", "holder"); err != nil || !granted {
			t.Fatalf("자리 %v, %v", granted, err)
		}
	}
	if _, err := slots.renew(t.Context(), "holder"); err != nil {
		t.Fatal(err)
	}
	if usage, err := slots.Usage(t.Context()); err != nil || len(usage) != 1 {
		t.Errorf("자리 %v, %v", usage, err)
	}
	if err := slots.release(t.Context(), "holder"); err != nil {
		t.Fatal(err)
	}

	countsRuns(t, owner, db)
}

// 예산 API의 역할로도 세고 정산하며 차단을 남긴다.
func TestRoles_BudgetAPI(t *testing.T) {
	owner := testenv.Postgres(t, migrations)
	countsRuns(t, owner, testenv.As(t, owner, "bot_budget_api"))
}

// countsRuns는 db의 역할로 실행을 세고 호출을 예약해 정산한다. 상한에 닿으면 알림과 차단을 남기고 차단된 봇을 거부한다.
func countsRuns(t *testing.T, owner, db string) {
	t.Helper()
	daily := openDaily(t, db, &botdef.Budget{MaxRunsPerDay: 10, MaxCostPerDay: 0.02, MaxTokensPerRun: 100000})
	for range 2 { // 둘째는 있는 하루 행을 잠근다
		if err := daily.Start(t.Context(), "a", "run"); err != nil {
			t.Fatal(err)
		}
	}
	var p model
	for p = range daily.config.prices {
		break
	}
	call := Call{Provider: p.provider, Model: p.name, InputTokens: 10, MaxOutputTokens: 10}
	for range 2 { // 둘째는 같은 call_id를 다시 예약한다
		if _, err := daily.reserve(t.Context(), "a", "run", "call", call); err != nil {
			t.Fatal(err)
		}
	}
	if err := daily.settle(t.Context(), "a", "run", "call", &Usage{InputTokens: 10, OutputTokens: 5}); err != nil {
		t.Fatal(err)
	}

	// 하루 비용 상한을 낮춰 다음 실행이 알림과 차단을 남기게 한다.
	strict := openDaily(t, db, &botdef.Budget{MaxRunsPerDay: 10, MaxCostPerDay: 1e-9, MaxTokensPerRun: 100000})
	wantRefused(t, strict.Start(t.Context(), "a", "run2"), Exceeded, DailyCost)
	wantRefused(t, daily.Start(t.Context(), "a", "run3"), Blocked, "")

	conn, err := pgx.Connect(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(t.Context()) }()
	var notices, blocks int
	if err := conn.QueryRow(t.Context(), "SELECT (SELECT count(*) FROM budget_notice), (SELECT count(*) FROM bot_block)").
		Scan(&notices, &blocks); err != nil || notices != 1 || blocks != 1 {
		t.Errorf("알림 %d, 차단 %d, %v", notices, blocks, err)
	}
}
