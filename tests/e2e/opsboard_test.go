//go:build integration

package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-workkit/ops-board/alert"
	"github.com/ai-workkit/ops-board/metrics"
	"github.com/ai-workkit/ops-board/rules"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/handler/opsboard"
	"github.com/ai-workkit/bot-runtime/inbox"
	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
)

const opsboardData = "../../handler/opsboard/testdata/"

// prometheus는 demo-shop의 요청 절반이 오류인 가짜 서버의 조회 클라이언트다.
func prometheus(t *testing.T) *metrics.Prometheus {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind, result, query := "matrix", "", r.FormValue("query")
		if strings.HasSuffix(r.URL.Path, "/query") {
			kind = "vector"
			if value := "1000"; strings.Contains(query, "calls_total") {
				if strings.Contains(query, "status_code") {
					value = "500"
				}
				result = fmt.Sprintf(`{"metric":{},"value":[%d,%q]}`, time.Now().Unix(), value)
			}
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":%q,"result":[%s]}}`, kind, result)
	}))
	t.Cleanup(server.Close)
	p, err := metrics.NewPrometheus(server.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func load[T any](t *testing.T, name string, read func(f *os.File) (T, error)) T {
	t.Helper()
	f, err := os.Open(opsboardData + name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	v, err := read(f)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// diesOnce는 알림을 낸 첫 시도의 결과를 버린다. 알림을 남긴 뒤 결과를 넘기기 전에 죽은 활동을 대신한다.
type diesOnce struct {
	handler.Handler
	died atomic.Bool
}

func (d *diesOnce) Handle(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
	out, proposals, err := d.Handler.Handle(ctx, t)
	if err == nil && out.Body != "" && d.died.CompareAndSwap(false, true) {
		return task.Output{}, nil, errors.New("알림을 남긴 뒤 죽음")
	}
	return out, proposals, err
}

// 관문의 Socket Mode 수신은 inbox에 넣는 것으로 대신한다. bots/의 정의는 꺼진 채로 두고 테스트용 정의를 쓴다.
func TestOpsBoard_ScheduleToCardAndButtonToVote(t *testing.T) {
	s := newStack(t)
	if err := os.CopyFS(filepath.Join(s.bots, "ops-board"), os.DirFS(opsboardData+"bots/ops-board")); err != nil {
		t.Fatal(err)
	}
	edit(t, s.settings, `"values": {`, `"values": {"ops_alert_room": ["C0OPS"], `)
	alerts := filepath.Join(t.TempDir(), "alerts.db")
	bot, err := opsboard.New(opsboard.Config{AlertsDB: alerts, Metrics: prometheus(t),
		Burn: load(t, "burn.yaml", func(f *os.File) (rules.Burn, error) { return rules.LoadBurn(f) }),
		Card: load(t, "card.yaml", func(f *os.File) (rules.Card, error) { return rules.LoadCard(f) })})
	if err != nil {
		t.Fatal(err)
	}
	dying := &diesOnce{Handler: bot}
	s.handlers["ops-board"] = dying
	s.start(t)

	defs, err := dispatch.OpenDefinitions(s.bots, s.settings)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := schedule.New(s.temporal, schedule.Config{Workflow: dispatch.WorkflowType, TaskQueue: (*botdef.Definition).Queue,
		Blocked: func(context.Context, string) bool { return false }})
	w := worker.New(s.temporal, schedule.TaskQueue, worker.Options{DisableWorkflowWorker: true})
	scheduler.Register(w)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	if _, err := scheduler.Sync(t.Context(), defs.Index()); err != nil {
		t.Fatal(err)
	}
	runs := func(trigger string) (found []span) {
		for _, r := range s.langfuse.roots("ops-board") {
			if r.attrs["bot.trigger"] == trigger {
				found = append(found, r)
			}
		}
		return found
	}
	// 매분 도는 예약이라 기다리는 동안 저절로 시작한 실행이 섞일 수 있다. 몇 번을 돌아도, 첫 시도가 죽어도 카드는 하나다
	for n := 1; n <= 2; n++ {
		if err := s.temporal.ScheduleClient().GetHandle(t.Context(), "ops-board:schedule:burn").Trigger(t.Context(), client.ScheduleTriggerOptions{}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, fmt.Sprintf("예약 실행의 기록 %d건", n), func() bool { return len(runs("schedule")) >= n })
	}

	fingerprint := alert.Fingerprint("slo-burn", "demo-shop-errors")
	click := event.Received{Source: event.SourceSlack, App: "A0NOTIFY", Tenant: "T0", Type: "block_actions.alert_not_needed",
		DedupeKey: "A0NOTIFY:T0:U0HUMAN:alert_not_needed:1798000001.000100",
		Body: fmt.Appendf(nil, `{"type":"block_actions","user":{"id":"U0HUMAN"},"container":{"channel_id":"C0OPS","message_ts":"1798000000.000001"},`+
			`"response_url":"https://hooks.slack.com/actions/T0/1/a","actions":[{"action_id":"alert_not_needed","value":"%s/1"}]}`, fingerprint)}
	s.put(t, click)
	if got, err := s.received.Put(t.Context(), click); err != nil || got != inbox.Duplicate { // Slack이 다시 보낸 같은 클릭
		t.Fatalf("다시 온 클릭 %q, %v", got, err)
	}
	waitFor(t, "투표의 기록", func() bool { return len(runs("human")) > 0 })

	for _, r := range slices.Concat(runs("schedule"), runs("human")) {
		if r.attrs["bot.execution_status"] != "success" {
			t.Errorf("실행 기록 %v", r.attrs)
		}
	}
	if clicks := runs("human"); len(clicks) != 1 || clicks[0].attrs["bot.on_behalf_of"] != "slack:T0/U0HUMAN" {
		t.Errorf("버튼의 실행 %+v", clicks)
	}
	if !dying.died.Load() {
		t.Error("첫 시도가 죽지 않아 다시 시도를 확인하지 못함")
	}
	s.chat.mu.Lock()
	texts := slices.Clone(s.chat.texts)
	s.chat.mu.Unlock()
	if len(texts) != 1 || !strings.HasPrefix(texts[0], "C0OPS *[page] demo-shop-errors* 새 알림\n") || !strings.Contains(texts[0], "나쁜 요청 50.00%") {
		t.Errorf("Slack에 올린 글 %q", texts)
	}
	store, err := alert.OpenReadOnly(t.Context(), alerts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	votes, err := store.Votes(t.Context())
	if err != nil || len(votes) != 1 || votes[0].Fingerprint != fingerprint || votes[0].Value != alert.VoteNotNeeded {
		t.Errorf("남은 표 %+v, %v", votes, err)
	}
}
