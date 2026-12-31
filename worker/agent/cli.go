package agent

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/budget"
)

// mcpName은 CLI에 등록하는 도구 서버의 이름이다.
const mcpName = "bot-guard"

// mcpServer는 CLI가 샌드박스 안에서 띄울 도구 서버(bot-guard mcp)다. 정의에 도구가 없으면 nil로 넘긴다.
type mcpServer struct {
	launcher string // bot-guard 실행 파일
	address  string // 도구 프록시의 127.0.0.1:<포트>
	tools    []string
}

func (s *mcpServer) command() []string { return []string{"mcp", "--connect", s.address} }

// cli는 비대화 실행 인자와 출력 해석이다. 프롬프트는 표준 입력으로 넘긴다. 인자는 프로세스 목록에 보이고 길이가 제한된다.
type cli struct {
	args  func(botdef.Model, *mcpServer, *answerForm) ([]string, error)
	parse func(stdout []byte) (string, error)
	// structured는 answerForm을 넘긴 실행의 답(JSON)이다. 형식에 맞는지는 활동이 다시 본다.
	structured func(stdout []byte) (string, error)
	// usage는 CLI가 알려 준 실행 전체의 사용량이다. 알려 주지 않았거나 0이면 nil이다.
	usage func(stdout []byte) *budget.Usage
	// connected는 도구 서버가 붙은 채 실행됐는지 본다. nil이면 붙지 않았을 때 CLI가 스스로 실패한다.
	connected func(stdout []byte) bool
}

// answerForm은 CLI에 넘길 답의 형식이다. 답이 글이면 nil이다.
type answerForm struct {
	schema string // JSON Schema
	file   string // 같은 스키마를 적은 실행 디렉터리의 파일
}

// clis의 키는 bot.v1의 agent.cli 값이다.
// 두 CLI 모두 자체 권한 확인을 끈다. 답할 사람이 없고, 읽기·쓰기·네트워크는 bot-guard 정책이 막는다.
var clis = map[string]cli{
	"claude-code": {claudeArgs, parseClaude, structuredClaude, claudeUsage, claudeConnected},
	"codex":       {codexArgs, parseCodex, parseCodex, codexUsage, nil},
}

func claudeArgs(m botdef.Model, mcp *mcpServer, form *answerForm) ([]string, error) {
	format := []string{"--output-format", "json"}
	var servers []string
	if mcp != nil {
		// 도구 서버가 붙었는지는 stream-json의 첫 이벤트에만 나온다
		format = []string{"--output-format", "stream-json", "--verbose"}
		type server struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		}
		config, err := json.Marshal(map[string]map[string]server{"mcpServers": {mcpName: {mcp.launcher, mcp.command()}}})
		if err != nil {
			return nil, err
		}
		servers = []string{"--mcp-config", string(config), "--strict-mcp-config"}
	}
	args := append([]string{"claude", "--print"}, format...)
	args = append(args,
		"--bare", // 작업 디렉터리와 홈의 훅, MCP 서버, CLAUDE.md를 읽지 않는다
		"--no-session-persistence", "--permission-mode", "bypassPermissions", "--model", m.Name)
	if m.ReasoningEffort != "" {
		args = append(args, "--effort", m.ReasoningEffort)
	}
	if form != nil {
		args = append(args, "--json-schema", form.schema)
	}
	return append(args, servers...), nil
}

type claudeEvent struct {
	Type       string         `json:"type"`
	Subtype    string         `json:"subtype"`
	IsError    *bool          `json:"is_error"`
	Result     *string        `json:"result"`
	Structured jsontext.Value `json:"structured_output"`
	MCPServers []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"mcp_servers"`
	// ModelUsage는 하위 에이전트까지 합친 모델별 사용량이다. usage 필드는 하위 에이전트를 빼고 센다.
	ModelUsage map[string]struct {
		Input      int64 `json:"inputTokens"`
		Output     int64 `json:"outputTokens"`
		CacheRead  int64 `json:"cacheReadInputTokens"`
		CacheWrite int64 `json:"cacheCreationInputTokens"`
	} `json:"modelUsage"`
}

// claudeEvents는 json 형식의 결과 하나나 stream-json의 이벤트들을 읽고 keep이 고른 마지막 이벤트를 돌려준다. 없으면 빈 이벤트다.
func claudeEvents(stdout []byte, keep func(claudeEvent) bool) (last claudeEvent, err error) {
	d := jsontext.NewDecoder(bytes.NewReader(stdout))
	for {
		var event claudeEvent
		if err := json.UnmarshalDecode(d, &event); errors.Is(err, io.EOF) {
			return last, nil
		} else if err != nil {
			return claudeEvent{}, err
		}
		if keep(event) {
			last = event
		}
	}
}

func isResult(e claudeEvent) bool { return e.Type == "result" }

// parseClaude는 마지막 결과를 읽는다. 인증 실패는 subtype이 success이고 is_error만 true다.
func parseClaude(stdout []byte) (string, error) {
	res, err := claudeEvents(stdout, isResult)
	if err != nil {
		return "", err
	}
	if res.IsError == nil || *res.IsError || res.Result == nil {
		return "", errors.New("성공한 result가 아님")
	}
	return *res.Result, nil
}

// structuredClaude는 --json-schema로 받은 답이다. 형식에 맞는 답을 만들지 못한 실행에는 structured_output이 없다.
func structuredClaude(stdout []byte) (string, error) {
	res, err := claudeEvents(stdout, isResult)
	if err != nil {
		return "", err
	}
	if res.IsError == nil || *res.IsError || len(res.Structured) == 0 {
		return "", errors.New("structured_output이 있는 성공한 result가 아님")
	}
	return string(res.Structured), nil
}

func claudeUsage(stdout []byte) *budget.Usage {
	res, err := claudeEvents(stdout, isResult)
	if err != nil {
		return nil
	}
	var u budget.Usage
	for _, m := range res.ModelUsage {
		u.InputTokens += m.Input
		u.OutputTokens += m.Output
		u.CacheReadTokens += m.CacheRead
		u.CacheWriteTokens += m.CacheWrite
	}
	return nonzero(u)
}

func claudeConnected(stdout []byte) bool {
	first, err := claudeEvents(stdout, func(e claudeEvent) bool { return e.Type == "system" && e.Subtype == "init" })
	if err != nil {
		return false
	}
	for _, s := range first.MCPServers {
		if s.Name == mcpName {
			return s.Status == "connected"
		}
	}
	return false
}

func codexArgs(m botdef.Model, mcp *mcpServer, form *answerForm) ([]string, error) {
	args := []string{
		"codex", "exec", "--json", "--ephemeral", "--skip-git-repo-check",
		"--dangerously-bypass-approvals-and-sandbox", "--model", m.Name,
	}
	if m.ReasoningEffort != "" {
		args = append(args, "--config", fmt.Sprintf("model_reasoning_effort=%q", m.ReasoningEffort))
	}
	if form != nil {
		args = append(args, "--output-schema", form.file)
	}
	if mcp != nil {
		// --config의 값은 TOML로 읽는다. JSON 문자열과 배열은 TOML에서도 같은 값이다
		launcher, err := json.Marshal(mcp.launcher)
		if err != nil {
			return nil, err
		}
		command, err := json.Marshal(mcp.command())
		if err != nil {
			return nil, err
		}
		tools, err := json.Marshal(mcp.tools)
		if err != nil {
			return nil, err
		}
		args = append(args, "--ignore-user-config") // 홈의 설정에 있는 다른 MCP 서버를 읽지 않는다
		for _, kv := range []string{
			"command=" + string(launcher), "args=" + string(command), "enabled_tools=" + string(tools),
			`env_vars=["HTTP_PROXY"]`, // 도구 서버가 샌드박스 밖의 프록시에 닿는 길. Codex는 물려주지 않는다
			"required=true",           // 붙지 않으면 도구 없이 답하지 않고 실패한다
		} {
			args = append(args, "--config", "mcp_servers."+mcpName+"."+kv)
		}
	}
	return append(args, "-"), nil
}

type codexEvent struct {
	Type string `json:"type"`
	Item struct {
		Type string  `json:"type"`
		Text *string `json:"text"`
	} `json:"item"`
	Usage struct {
		Input       int64 `json:"input_tokens"` // 캐시에서 읽은 토큰을 포함한다
		CachedInput int64 `json:"cached_input_tokens"`
		Output      int64 `json:"output_tokens"`
	} `json:"usage"`
}

func codexEvents(stdout []byte, each func(codexEvent)) error {
	for line := range bytes.Lines(stdout) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var event codexEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return err
		}
		each(event)
	}
	return nil
}

// parseCodex는 JSONL 이벤트에서 마지막 agent_message를 고른다. 재연결도 error 이벤트로 나오므로
// 성공 여부는 마지막 turn 이벤트로 정한다.
func parseCodex(stdout []byte) (string, error) {
	var message *string
	completed := false
	err := codexEvents(stdout, func(event codexEvent) {
		switch event.Type {
		case "item.completed":
			if event.Item.Type == "agent_message" {
				message = event.Item.Text
			}
		case "turn.completed":
			completed = true
		case "turn.failed":
			completed = false
		}
	})
	if err != nil {
		return "", err
	}
	if !completed || message == nil {
		return "", errors.New("끝난 turn의 답이 없음")
	}
	return *message, nil
}

// codexUsage는 마지막 turn.completed의 사용량이다. exec 실행은 turn이 하나다.
func codexUsage(stdout []byte) *budget.Usage {
	var u budget.Usage
	if err := codexEvents(stdout, func(event codexEvent) {
		if event.Type == "turn.completed" {
			u = budget.Usage{
				InputTokens:     event.Usage.Input - event.Usage.CachedInput,
				CacheReadTokens: event.Usage.CachedInput, OutputTokens: event.Usage.Output,
			}
		}
	}); err != nil {
		return nil
	}
	return nonzero(u)
}

// nonzero는 입력이나 출력이 0인 사용량을 모르는 값으로 바꾼다. 비정상으로 끝난 CLI는 쓴 토큰을 0으로 적기도 한다.
func nonzero(u budget.Usage) *budget.Usage {
	if u.InputTokens+u.CacheReadTokens+u.CacheWriteTokens < 1 || u.OutputTokens < 1 {
		return nil
	}
	return &u
}

// loopback은 정책의 네트워크 허용 목록에서 도구 프록시의 주소를 고른다. bot-guard는 루프백을 127.0.0.1:<포트>로만 받는다.
func loopback(domains []string) (address string, err error) {
	for _, d := range domains {
		if !strings.HasPrefix(d, "127.0.0.1:") {
			continue
		}
		if address != "" {
			return "", fmt.Errorf("루프백 주소가 둘 이상임: %s, %s", address, d)
		}
		address = d
	}
	return address, nil
}
