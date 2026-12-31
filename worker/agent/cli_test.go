package agent

import (
	"testing"

	"github.com/ai-workkit/bot-runtime/budget"
)

func TestParse(t *testing.T) {
	const reconnect = `{"type":"error","message":"Reconnecting... 1/5"}` + "\n"
	const answer = `{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"중간"}}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_2","type":"command_execution","command":"ls","text":"파일"}}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_3","type":"agent_message","text":"마지막"}}` + "\n"
	const done = `{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}` + "\n"
	for name, c := range map[string]struct {
		cli, stdout, want string
		ok                bool
	}{
		"claude 성공":          {"claude-code", `{"type":"result","subtype":"success","is_error":false,"result":"답","usage":{}}`, "답", true},
		"claude 빈 답":         {"claude-code", `{"type":"result","is_error":false,"result":""}`, "", true},
		"claude 오류":          {"claude-code", `{"type":"result","subtype":"success","is_error":true,"result":"Not logged in"}`, "", false},
		"claude result 없음":   {"claude-code", `{"type":"result","subtype":"error_max_turns","is_error":false}`, "", false},
		"claude is_error 없음": {"claude-code", `{"type":"result","result":"답"}`, "", false},
		"claude 다른 종류":       {"claude-code", `{"type":"system","is_error":false,"result":"답"}`, "", false},
		"claude 빈 출력":        {"claude-code", ``, "", false},
		"claude JSON 아님":     {"claude-code", `답`, "", false},
		"codex 성공":           {"codex", reconnect + answer + done, "마지막", true},
		"codex 실패":           {"codex", answer + `{"type":"turn.failed","error":{"message":"x"}}`, "", false},
		"codex 끝난 뒤 실패":      {"codex", answer + done + `{"type":"turn.failed","error":{"message":"x"}}`, "", false},
		"codex 끝나지 않음":       {"codex", answer, "", false},
		"codex 답 없음":         {"codex", done, "", false},
		"codex JSON 아님":      {"codex", answer + "잘린 줄\n" + done, "", false},
	} {
		got, err := clis[c.cli].parse([]byte(c.stdout))
		if got != c.want || (err == nil) != c.ok {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

func TestUsage(t *testing.T) {
	const models = `"modelUsage":{"example-model":{"inputTokens":10,"outputTokens":20,"cacheReadInputTokens":300,"cacheCreationInputTokens":40,"costUSD":1},` +
		`"example-small":{"inputTokens":1,"outputTokens":2,"cacheReadInputTokens":3,"cacheCreationInputTokens":4}}`
	for name, c := range map[string]struct {
		cli, stdout string
		want        *budget.Usage
	}{
		"claude 모델별 합": {"claude-code", `{"type":"result","is_error":false,"result":"답","usage":{"input_tokens":1,"output_tokens":1},` + models + `}`,
			&budget.Usage{InputTokens: 11, OutputTokens: 22, CacheReadTokens: 303, CacheWriteTokens: 44}},
		"claude 오류 결과": {"claude-code", `{"type":"result","is_error":true,"result":"x",` + models + `}`,
			&budget.Usage{InputTokens: 11, OutputTokens: 22, CacheReadTokens: 303, CacheWriteTokens: 44}},
		"claude 마지막 결과가 누계": {"claude-code", `{"type":"result","modelUsage":{"m":{"inputTokens":1,"outputTokens":1}}}` + "\n" + `{"type":"result","modelUsage":{"m":{"inputTokens":2,"outputTokens":2}}}`,
			&budget.Usage{InputTokens: 2, OutputTokens: 2}},
		"claude 모델별 값 없음": {"claude-code", `{"type":"result","is_error":false,"result":"답","usage":{"input_tokens":1,"output_tokens":1}}`, nil},
		"claude 0":        {"claude-code", `{"type":"result","is_error":true,"modelUsage":{"m":{"inputTokens":0,"outputTokens":0}}}`, nil},
		"claude 잘린 출력":    {"claude-code", `{"type":"result",` + models, nil},
		"codex 캐시를 뺌":     {"codex", `{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":60,"output_tokens":5}}`, &budget.Usage{InputTokens: 40, CacheReadTokens: 60, OutputTokens: 5}},
		"codex 사용량 없음":    {"codex", `{"type":"turn.completed"}`, nil},
		"codex 실패":        {"codex", `{"type":"turn.failed","error":{"message":"x"}}`, nil},
	} {
		got := clis[c.cli].usage([]byte(c.stdout))
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("%s: %+v, 기대값 %+v", name, got, c.want)
		}
	}
}

func TestClaudeConnected(t *testing.T) {
	for name, c := range map[string]struct {
		stdout string
		want   bool
	}{
		"붙음":      {`{"type":"system","subtype":"init","mcp_servers":[{"name":"bot-guard","status":"connected"}]}`, true},
		"실패":      {`{"type":"system","subtype":"init","mcp_servers":[{"name":"bot-guard","status":"failed"}]}`, false},
		"아직":      {`{"type":"system","subtype":"init","mcp_servers":[{"name":"bot-guard","status":"pending"}]}`, false},
		"다른 서버":   {`{"type":"system","subtype":"init","mcp_servers":[{"name":"other","status":"connected"}]}`, false},
		"설정을 건너뜀": {`{"type":"system","subtype":"init","mcp_servers":[],"mcp_server_errors":[{"name":"bot-guard","type":"invalid_config"}]}`, false},
		"이벤트 없음":  {`{"type":"result","is_error":false,"result":"답"}`, false},
	} {
		if got := claudeConnected([]byte(c.stdout)); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
