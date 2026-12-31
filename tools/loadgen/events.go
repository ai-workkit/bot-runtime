package main

import "fmt"

// Slack 앱 id. 디스패처 설정의 slack_apps.chat과 같아야 이벤트가 정의에 맞는다.
const slackAppID = "A0LOADGEN"

const (
	kindDeclarative = "declarative"
	kindHandler     = "handler"
	kindAgent       = "agent"
)

// 정의의 종류는 번호 순서로 돌아간다. 처리기는 GitHub, 나머지는 Slack 이벤트를 받는다.
var kinds = []string{kindDeclarative, kindHandler, kindAgent}

const minBots = 3 // 종류마다 하나

func checkCount(n int) error {
	if n < minBots || n > 999 {
		return fmt.Errorf("봇 수는 %d~999여야 함: %d", minBots, n)
	}
	return nil
}

func channel(bot int) string    { return fmt.Sprintf("C0LOAD%03d", bot) }
func repository(bot int) string { return fmt.Sprintf("loadgen/bot-%03d", bot) }

// places는 봇마다 하나씩 있는 방과 저장소다. 이벤트 하나는 정의 하나에만 맞는다.
func places(bots int) (channels, repos []string) {
	for i := range bots {
		if kinds[i%len(kinds)] == kindHandler {
			repos = append(repos, repository(i))
		} else {
			channels = append(channels, channel(i))
		}
	}
	return channels, repos
}

// 본문은 key와 place만으로 정해진다. 재전송은 같은 바이트여야 한다.

func slackBody(key, channel string) []byte {
	return fmt.Appendf(nil, `{"team_id":"T0LOADGEN","api_app_id":%q,"type":"event_callback","event_id":%q,"event_time":1798000000,`+
		`"event":{"type":"app_mention","user":"U0LOADGEN","text":"<@U0BOT> 부하 이벤트 %s","ts":"1798000000.000100","event_ts":"1798000000.000100","channel":%q}}`,
		slackAppID, key, key, channel)
}

func githubBody(key, repo string) []byte {
	return fmt.Appendf(nil, `{"action":"opened","number":1,"pull_request":{"number":1,"title":"부하 이벤트 %s",`+
		`"user":{"login":"loadgen","type":"User"},"changed_files":3,"additions":120,"deletions":4},`+
		`"repository":{"full_name":%q,"owner":{"login":"loadgen"}},"sender":{"login":"loadgen","type":"User"}}`, key, repo)
}
