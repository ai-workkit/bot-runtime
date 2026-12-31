package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ai-workkit/bot-runtime/dispatch"
)

// 모델 제공자는 어느 워커에도 없는 이름이다. 정의를 그대로 켜도 실제 모델을 부르지 않는다.
const modelLines = `models:
  - provider: loadgen
    name: loadgen-model
    reasoning_effort: medium
`

const slackTrigger = `triggers:
  - source: slack
    app: chat
    events: [app_mention]
    filter:
      channels: [config.%s]
`

// writeBots는 out/bots에 켜진 정의 count개와 runtime.yaml을, out/settings.json에 디스패처 설정을 쓴다.
func writeBots(out string, count int) error {
	if err := os.Mkdir(out, 0o755); err != nil {
		return err
	}
	bots := filepath.Join(out, "bots")
	settings := dispatch.Settings{SlackApps: map[string]string{"chat": slackAppID}, Values: map[string][]string{}}
	for i := range count {
		kind := kinds[i%len(kinds)]
		id := fmt.Sprintf("load-%s-%03d", kind, i)
		dir := filepath.Join(bots, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if kind != kindHandler {
			settings.Values[room(i)] = []string{channel(i)}
			if err := os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("부하 시험용 정의다.\n"), 0o644); err != nil {
				return err
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "bot.yaml"), []byte(definition(id, kind, i)), 0o644); err != nil {
			return err
		}
	}
	runtime := fmt.Sprintf("# loadgen이 만든 부하 시험용 값이다.\nmax_total_concurrency: %d\ninternal_providers: []\n", count)
	if err := os.WriteFile(filepath.Join(bots, "runtime.yaml"), []byte(runtime), 0o644); err != nil {
		return err
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, "settings.json"), append(data, '\n'), 0o644)
}

func room(bot int) string { return fmt.Sprintf("load_room_%03d", bot) }

func definition(id, kind string, bot int) string {
	// 처리기는 core 큐로 보낸다. 큐를 선언형과 함께 쓰면 워커가 모르는 모델 제공자 때문에 뜨지 않는다.
	tier, tokens, cost := "domain", 1000, "0.01"
	if kind == kindHandler {
		tier, tokens, cost = "core", 0, "0"
	}
	text := fmt.Sprintf("id: %s\nowner: loadgen\ntier: %s\nenabled: true\nkind: %s\n", id, tier, kind)
	switch kind {
	case kindHandler:
		text += "entry: pr-size\n" + fmt.Sprintf(`triggers:
  - source: github
    events: [pull_request.opened]
    filter:
      repositories: [%s]
`, repository(bot)) + "models: []\n"
	case kindAgent:
		text += "agent:\n  cli: claude-code\n  sandbox_policy: read-only-repo\n"
		fallthrough
	default:
		text += fmt.Sprintf(slackTrigger, room(bot)) + "prompt:\n  file: prompt.md\n" + modelLines
	}
	return text + fmt.Sprintf(`tools: []
actions: []
output:
  publish: none
data_scope: internal
budget:
  max_concurrency: 1
  max_runs_per_day: 1000000
  max_tokens_per_run: %d
  timeout: 2m
  max_cost_per_day: %s
`, tokens, cost)
}
