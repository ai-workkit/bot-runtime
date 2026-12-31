package publish

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/ai-workkit/bot-runtime/budget"
)

// noticeApp은 알림을 올리는 앱이다.
const noticeApp = "notify"

// noticeText는 알림에 적는 이유다. 하루에 한 번만 알리므로 그날의 동작을 적는다.
var noticeText = map[budget.Reason]string{
	budget.DailyRuns:  "하루 실행 수 상한에 닿아 새 실행을 거부함",
	budget.DailyCost:  "하루 비용 상한을 넘을 실행이나 모델 호출을 거부함. 쓴 비용이 상한에 닿았으면 다음 UTC 자정까지 새 실행을 받지 않음",
	budget.UsageSpike: "하루 토큰 사용량이 급증해 UTC 자정까지 새 실행과 모델 호출을 거부함",
	budget.RunSteps:   "실행 하나의 단계 수 상한을 넘을 모델 호출을 거부함",
	budget.RunTokens:  "실행 하나의 토큰 상한을 넘을 모델 호출을 거부함",
	budget.RunCost:    "실행 하나의 비용 상한을 넘을 모델 호출을 거부함",
}

// 정의의 id와 같은 형식이다. budget_notice는 모델을 부르는 워커가 넣으므로 값을 그대로 믿지 않는다.
var botIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)

// PostNotice는 봇이 넘은 예산 상한 하나를 알림 방에 올린다. (*budget.Daily).SendNotices에 넘긴다.
func (p *Publisher) PostNotice(ctx context.Context, n budget.Notice) error {
	reason := noticeText[n.Reason]
	if reason == "" || !botIDRE.MatchString(n.BotID) {
		return errors.New("publish: 알림의 봇 id나 이유의 형식이 다름")
	}
	app := p.Slack[noticeApp]
	if app == nil || p.NoticeRoom == "" {
		return errors.New("publish: 알림 방이나 알림 앱의 토큰이 설정에 없음")
	}
	owner := "켜진 정의가 없음"
	if def := p.Index.Bot(n.BotID); def != nil {
		owner = def.Owner
	}
	_, err := app.send(ctx, slackMessage{Channel: p.NoticeRoom, Parse: "none",
		Text: fmt.Sprintf("예산 상한 알림: %s (담당: %s)\n%s UTC, %s", n.BotID, owner, n.Day.Format(time.DateOnly), reason)})
	return err
}
