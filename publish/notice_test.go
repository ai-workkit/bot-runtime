package publish

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/bot-runtime/budget"
)

func noticePublisher(t *testing.T, slack *server) *Publisher {
	t.Helper()
	p := publisher(t, map[string]string{"answer-bot": answerBot}, nil, slack, nil)
	p.Slack["notify"] = &Slack{token: func() (string, error) { return "notify-token", nil }, client: slack.Client(), url: slack.URL}
	p.NoticeRoom = "C0NOTICE"
	return p
}

func TestPostNotice(t *testing.T) {
	slack := serve(t, func(w http.ResponseWriter, _ request) {
		answerSlack(w, `{"ok":true,"channel":"C0NOTICE","ts":"1.000001"}`)
	})
	p := noticePublisher(t, slack)
	day := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		notice budget.Notice
		text   string
	}{
		{budget.Notice{BotID: "answer-bot", Day: day, Reason: budget.DailyRuns},
			`예산 상한 알림: answer-bot (담당: platform-team)\n2026-03-10 UTC, 하루 실행 수 상한에 닿아 새 실행을 거부함`},
		// 알리기 전에 정의를 껐어도 알린다.
		{budget.Notice{BotID: "off-bot", Day: day, Reason: budget.RunSteps},
			`예산 상한 알림: off-bot (담당: 켜진 정의가 없음)\n2026-03-10 UTC, 실행 하나의 단계 수 상한을 넘을 모델 호출을 거부함`},
	} {
		if err := p.PostNotice(t.Context(), c.notice); err != nil {
			t.Fatal(err)
		}
		got := slack.posts()
		want := request{"POST /", "Bearer notify-token",
			`{"channel":"C0NOTICE","text":"` + c.text + `","parse":"none","link_names":false,"unfurl_links":false,"unfurl_media":false}`}
		if got[len(got)-1] != want {
			t.Errorf("요청 %+v", got[len(got)-1])
		}
	}
	for _, r := range []budget.Reason{budget.DailyRuns, budget.DailyCost, budget.UsageSpike, budget.RunSteps, budget.RunTokens, budget.RunCost} {
		if err := p.PostNotice(t.Context(), budget.Notice{BotID: "answer-bot", Day: day, Reason: r}); err != nil {
			t.Errorf("%s: %v", r, err)
		}
	}
}

// 알림 행은 모델을 부르는 워커가 넣는다. 글을 넣은 행은 올리지 않는다.
func TestPostNotice_Refuses(t *testing.T) {
	slack := serve(t, func(http.ResponseWriter, request) { t.Error("거부할 알림을 올림") })
	for name, n := range map[string]budget.Notice{
		"봇 id 자리의 글": {BotID: "<!channel> 확인하세요", Reason: budget.DailyRuns},
		"긴 봇 id":     {BotID: strings.Repeat("a", 41), Reason: budget.DailyRuns},
		"모르는 이유":     {BotID: "answer-bot", Reason: "other"},
	} {
		if noticePublisher(t, slack).PostNotice(t.Context(), n) == nil {
			t.Errorf("%s: 올림", name)
		}
	}
	for _, change := range []func(*Publisher){
		func(p *Publisher) { p.NoticeRoom = "" },
		func(p *Publisher) { delete(p.Slack, "notify") },
	} {
		p := noticePublisher(t, slack)
		change(p)
		if p.PostNotice(t.Context(), budget.Notice{BotID: "answer-bot", Reason: budget.DailyRuns}) == nil {
			t.Error("설정 없이 올림")
		}
	}
	// 보내지 못한 알림은 오류여야 SendNotices가 보낸 것으로 적지 않는다.
	p := noticePublisher(t, serve(t, func(w http.ResponseWriter, _ request) { answerSlack(w, `{"ok":false,"error":"channel_not_found"}`) }))
	if p.PostNotice(t.Context(), budget.Notice{BotID: "answer-bot", Reason: budget.DailyRuns}) == nil {
		t.Error("거부된 알림을 보낸 것으로 봄")
	}
}
