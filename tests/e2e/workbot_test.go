//go:build integration

package e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ai-workkit/work-bot/slackevent"

	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/handler/workbot"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/worker/declarative/guardproxy"
)

// quiet는 부른 뒤에 아무도 답하지 않은 스레드다.
type quiet struct{}

func (quiet) RepliesAfter(context.Context, string, string, string) ([]slackevent.Message, error) {
	return nil, nil
}

// 관문의 Socket Mode 수신은 inbox에 넣는 것으로 대신한다. bots/의 정의는 꺼진 채로 두고 사본만 켠다.
func TestWorkBot_AnswersMentionOnce(t *testing.T) {
	s := newStack(t)
	if err := os.CopyFS(filepath.Join(s.bots, "work-bot"), os.DirFS("../../bots/work-bot")); err != nil {
		t.Fatal(err)
	}
	edit(t, filepath.Join(s.bots, "work-bot", "bot.yaml"), "enabled: false", "enabled: true")

	ontology := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // 온톨로지 앞의 bot-guard 프록시
		if body, _ := io.ReadAll(r.Body); string(body) != `{"tool":"board_issues","args":{"team":"platform-team"}}` {
			t.Errorf("프록시가 받은 요청 %s", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "body": `{"objects":[{"type":"Issue","id":"issue:I_5",
"observed_at":"2026-12-31T03:00:00Z","stale":false,"properties":{"key":"example-org/example-repo#5","title":"A&B 고치기","status":"open",
"assignee":"person:p1","labels":[],"url":"https://github.com/example-org/example-repo/issues/5"}}],"next":""}`})
	}))
	t.Cleanup(ontology.Close)
	proxy, err := guardproxy.New(ontology.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s.handlers["work-bot"], err = workbot.New(workbot.Config{Threads: quiet{}, Team: "platform-team",
		Queries: func(context.Context, task.Task) (workbot.Toolbox, func() error, error) {
			return proxy, func() error { return nil }, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	s.start(t)
	for key, text := range map[string]string{"EvIssue": "<@U0BOT> example-org/example-repo#5 상태", "EvClarify": "<@U0BOT> 안녕"} {
		body, err := json.Marshal(map[string]any{"type": "event_callback", "event_id": key, "event": map[string]string{
			"type": "app_mention", "channel": "C0WORK", "user": "U0HUMAN", "text": text, "ts": "1798000000.000100"}})
		if err != nil {
			t.Fatal(err)
		}
		s.put(t, event.Received{Source: event.SourceSlack, App: "A0CHAT", Tenant: "T0", Type: "app_mention", DedupeKey: key, Body: body})
	}
	waitFor(t, "work-bot의 기록 2건", func() bool { return len(s.langfuse.roots("work-bot")) == 2 })

	s.chat.mu.Lock()
	got := slices.Sorted(slices.Values(s.chat.texts))
	s.chat.mu.Unlock()
	// 온톨로지에서 읽은 답은 요청자에게만 가고 방에는 한 줄이 남는다. 되묻기는 읽은 것이 없어 방에 올라간다
	want := []string{
		"C0WORK *질문 확인*\n무엇을 확인할까요? 이슈는 소유자/저장소#번호, 문서는 찾는 주제를 적어 주세요.",
		"C0WORK 개인 메시지로 보냄",
		"D0HUMAN *확인한 것*\n• 「A&amp;B 고치기」의 상태는 open. 2026-12-31 03:00 UTC에 수집 [1]\n• 담당자가 있음 [1]\n*못 한 것*\n없음\n" +
			"*근거*\n[1] <https://github.com/example-org/example-repo/issues/5|example-org/example-repo#5>",
	}
	if !slices.Equal(got, want) {
		t.Errorf("Slack에 올린 글\n%s\n기대값\n%s", strings.Join(got, "\n---\n"), strings.Join(want, "\n---\n"))
	}
	var kinds []string
	for _, r := range s.langfuse.roots("work-bot") {
		kinds = append(kinds, r.attrs["bot.rule_id"]+" "+r.attrs["bot.work_bot.card_kind"]+" "+r.attrs["bot.execution_status"])
	}
	slices.Sort(kinds)
	if want := []string{"default-clarify clarify success", "issue-ref answer success"}; !slices.Equal(kinds, want) {
		t.Errorf("실행 기록 %q, 기대값 %q", kinds, want)
	}
}
