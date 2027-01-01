package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-runtime/budget"
)

// meter는 예산의 가짜다. 예약한 호출과 정산한 사용량을 적는다.
type meter struct {
	refuse  error // 예약의 거부
	granted int64 // 0이면 요청한 만큼
	calls   []budget.Call
	runs    []string
	usages  []*budget.Usage
	doubt   bool // 장부가 사용량을 믿지 않음
}

// Cost는 종류마다 다른 단가라 토큰을 섞어 세면 값이 달라진다.
func (m *meter) Cost(provider, name string, u budget.Usage) *float64 {
	if m.doubt || provider != "example" || name != "example-model" {
		return nil
	}
	usd := float64(u.InputTokens+10*u.CacheReadTokens+100*u.CacheWriteTokens) + 1000.5*float64(u.OutputTokens)
	return &usd
}

func (m *meter) Call(ctx context.Context, botID, runID string, c budget.Call, send func(context.Context, int64) (*budget.Usage, error)) error {
	m.calls, m.runs = append(m.calls, c), append(m.runs, botID+" "+runID)
	if m.refuse != nil {
		return m.refuse
	}
	granted := m.granted
	if granted == 0 {
		granted = c.MaxOutputTokens
	}
	usage, err := send(ctx, granted)
	m.usages = append(m.usages, usage)
	return err
}

// proxy는 이름만 있는 도구 목록을 주는 가짜 도구 프록시다.
func proxy(t *testing.T, tools ...string) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/tools" {
			t.Errorf("프록시가 받은 요청 %s %s", r.Method, r.URL.Path)
		}
		list := make([]string, len(tools))
		for i, name := range tools {
			list[i] = fmt.Sprintf(`{"name":%q,"description":"조회","input_schema":{"type":"object"}}`, name)
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"tools":[%s]}`, strings.Join(list, ","))
	}))
	t.Cleanup(s.Close)
	return s.Listener.Addr().String()
}

const (
	claudeInit   = `{"type":"system","subtype":"init","mcp_servers":[{"name":"bot-guard","status":"connected"}]}` + "\n"
	claudeAnswer = `{"type":"result","subtype":"success","is_error":false,"result":"답","modelUsage":{"example-model":{"inputTokens":100,"outputTokens":50}}}`
	codexAnswer  = `{"type":"item.completed","item":{"type":"agent_message","text":"답"}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":50}}`
)

func TestRun_Tools(t *testing.T) {
	for name, c := range map[string]struct{ stdout, args string }{
		"claude-code": {claudeInit + claudeAnswer, "claude --print --output-format stream-json --verbose --bare --no-session-persistence --permission-mode bypassPermissions --model example-model --effort high " +
			`--mcp-config {"mcpServers":{"bot-guard":{"command":"LAUNCHER","args":["mcp","--connect","ADDRESS"]}}} --strict-mcp-config`},
		"codex": {codexAnswer, `codex exec --json --ephemeral --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox --model example-model --config model_reasoning_effort="high" --ignore-user-config ` +
			`--config mcp_servers.bot-guard.command="LAUNCHER" --config mcp_servers.bot-guard.args=["mcp","--connect","ADDRESS"] --config mcp_servers.bot-guard.enabled_tools=["read_pull_request","read_issue"] ` +
			`--config mcp_servers.bot-guard.env_vars=["HTTP_PROXY"] --config mcp_servers.bot-guard.required=true -`},
	} {
		t.Run(name, func(t *testing.T) {
			address := proxy(t, "read_issue", "read_pull_request")
			f := setup(t, scenario{CLI: "print", Stdout: c.stdout, Domains: []string{address}}, "claude-code", name, "tools: []", "tools: [read_pull_request, read_issue]")
			r := f.runner(t)
			out, err := f.execute(t, r, job(r))
			if err != nil || out.Body != "답" {
				t.Fatalf("출력 %+v, %v", out, err)
			}
			want := strings.NewReplacer("LAUNCHER", r.launcher, "ADDRESS", address).Replace(c.args)
			if got := strings.Join(f.seen(t).Args, " "); got != want {
				t.Errorf("CLI 인자\n%s\n기대값\n%s", got, want)
			}
		})
	}
}

// 샌드박스 안의 에이전트는 프록시를 바로 부를 수 있으므로 정의에 없는 도구가 있는 프록시로는 CLI를 띄우지 않는다.
func TestRun_ToolsDiffer(t *testing.T) {
	closed := httptest.NewServer(nil)
	closed.Close()
	for name, c := range map[string]struct {
		address string
		message string
		retry   bool
	}{
		"프록시에 도구가 더 있음": {proxy(t, "read_issue", "read_pull_request"), "정의의 도구", false},
		"프록시에 도구가 없음":   {proxy(t, "read_pull_request"), "정의의 도구", false},
		"프록시가 뜨지 않음":    {closed.Listener.Addr().String(), "닿지 못함", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, scenario{CLI: "print", Stdout: claudeInit + claudeAnswer, Domains: []string{c.address}}, "tools: []", "tools: [read_issue]")
			r := f.runner(t)
			_, err := f.execute(t, r, job(r))
			wantFailure(t, err, ErrTypeTool, c.retry)
			if !strings.Contains(err.Error(), c.message) {
				t.Errorf("오류 %v에 %q가 없음", err, c.message)
			}
			if f.seen(t) != nil || len(f.meter.calls) > 0 {
				t.Errorf("CLI를 띄웠거나 예약함: %+v", f.meter.calls)
			}
		})
	}
}

// 샌드박스 안의 도구 호출은 볼 수 없다. 도구가 있는 정의의 답에는 객체를 모두 모았다고 적지 않는다.
func TestRun_EvidenceUnknownWithTools(t *testing.T) {
	for name, c := range map[string]struct {
		tools    string
		domains  []string
		complete bool
	}{
		"도구가 있음": {"tools: [read_issue]", []string{proxy(t, "read_issue")}, false},
		"도구가 없음": {"tools: []", nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, scenario{CLI: "print", Stdout: claudeInit + claudeAnswer, Domains: c.domains}, "tools: []", c.tools)
			r := f.runner(t)
			out, err := f.execute(t, r, job(r))
			if err != nil || out.EvidenceComplete != c.complete || len(out.EvidenceRefs) > 0 {
				t.Errorf("출력 %+v, %v", out, err)
			}
		})
	}
}

// 도구 서버 없이 나온 답을 정상 결과로 게시하지 않는다. 쓴 토큰은 정산한다.
func TestRun_ToolServerMissing(t *testing.T) {
	f := setup(t, scenario{CLI: "print", Stdout: strings.Replace(claudeInit, "connected", "failed", 1) + claudeAnswer, Domains: []string{proxy(t, "read_issue")}},
		"tools: []", "tools: [read_issue]")
	r := f.runner(t)
	_, err := f.execute(t, r, job(r))
	wantFailure(t, err, ErrTypeTool, false)
	if u := f.meter.usages; len(u) != 1 || u[0] == nil || *u[0] != (budget.Usage{InputTokens: 100, OutputTokens: 50}) {
		t.Errorf("정산 %+v", u)
	}
}

func TestRun_Settles(t *testing.T) {
	used := &budget.Usage{InputTokens: 100, OutputTokens: 50}
	result := func(input int, isError bool) string {
		return fmt.Sprintf(`{"type":"result","is_error":%t,"result":"답","modelUsage":{"m":{"inputTokens":%d,"outputTokens":50}}}`, isError, input)
	}
	for name, c := range map[string]struct {
		scenario scenario
		kind     string // 비면 성공
		usage    *budget.Usage
	}{
		"성공":              {scenario{CLI: "print", Stdout: result(100, false)}, "", used},
		"사용량을 모르는 성공":     {scenario{CLI: "ok"}, "", nil},
		"상한과 같음":          {scenario{CLI: "print", Stdout: result(950, false)}, "", &budget.Usage{InputTokens: 950, OutputTokens: 50}},
		"상한을 넘김":          {scenario{CLI: "print", Stdout: result(951, false)}, ErrTypeBudget, &budget.Usage{InputTokens: 951, OutputTokens: 50}},
		"오류 결과":           {scenario{CLI: "print", Stdout: result(100, true), Exit: 1}, ErrTypeExit, used},
		"사용량 없이 비정상 종료":   {scenario{CLI: "exit3"}, ErrTypeExit, nil},
		"런처의 거부":          {scenario{Launcher: "refuse"}, ErrTypeRefused, &budget.Usage{}},
		"너무 긴 답은 쓴 것":     {scenario{CLI: "long"}, ErrTypeOutput, nil},
		"결과의 usage만 있는 답": {scenario{CLI: "print", Stdout: `{"type":"result","is_error":false,"result":"답","usage":{"input_tokens":1,"output_tokens":1}}`}, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, c.scenario)
			r := f.runner(t)
			job := job(r)
			_, err := f.execute(t, r, job)
			if c.kind == "" && err != nil {
				t.Fatal(err)
			}
			if c.kind != "" {
				wantFailure(t, err, c.kind, false)
			}
			// 입력의 크기를 몰라 실행 전체를 출력으로 예약한다
			if want := (budget.Call{Provider: "example", Model: "example-model", MaxOutputTokens: 1000}); len(f.meter.calls) != 1 || f.meter.calls[0] != want {
				t.Errorf("예약 %+v, 기대값 %+v", f.meter.calls, want)
			}
			if f.meter.runs[0] != "helper "+job.TaskID {
				t.Errorf("예약한 실행 %q", f.meter.runs[0])
			}
			if got := f.meter.usages[0]; (got == nil) != (c.usage == nil) || got != nil && *got != *c.usage {
				t.Errorf("정산 %+v, 기대값 %+v", got, c.usage)
			}
		})
	}
}

func TestRun_BudgetRefusal(t *testing.T) {
	for name, c := range map[string]struct {
		meter *meter
		kind  string
		retry bool
	}{
		"상한을 넘음":      {&meter{refuse: temporal.NewNonRetryableApplicationError("넘음", budget.Exceeded, nil, budget.Reason("daily_cost"))}, budget.Exceeded, false},
		"DB 오류":       {&meter{refuse: errors.New("연결 끊김")}, ErrTypeBudgetStore, true},
		"앞 시도가 토큰을 씀": {&meter{granted: 999}, ErrTypeBudget, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, scenario{CLI: "ok"})
			f.config.Daily = c.meter
			r := f.runner(t)
			_, err := f.execute(t, r, job(r))
			wantFailure(t, err, c.kind, c.retry)
			if f.seen(t) != nil {
				t.Error("예산이 막은 작업의 CLI를 실행함")
			}
			if u := c.meter.usages; len(u) > 0 && (u[0] == nil || *u[0] != budget.Usage{}) {
				t.Errorf("정산 %+v, 기대값은 0", u[0])
			}
		})
	}
}

// 워커와 프록시가 갖는 토큰은 샌드박스 안의 CLI에 닿지 않는다(rt-wltoken.md 「샌드박스와 토큰」).
func TestAgent_EnvironmentHasNoToken(t *testing.T) {
	const token = "eyJhbGciOiJFUzI1NiJ9.workload.signature"
	file := filepath.Join(t.TempDir(), "workload-token")
	if err := os.WriteFile(file, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	// 워커 프로세스의 환경에 토큰과 토큰 파일의 경로가 있어도 넘기지 않는다
	t.Setenv("AGENT_TEST_WORKLOAD_TOKEN", token)
	t.Setenv("AGENT_TEST_WORKLOAD_TOKEN_FILE", file)
	t.Setenv("AGENT_TEST_MODEL_KEY", "model")
	for name, stdout := range map[string]string{"claude-code": claudeInit + claudeAnswer, "codex": codexAnswer} {
		t.Run(name, func(t *testing.T) {
			// 프록시는 bot-guard처럼 토큰 파일을 읽는다
			tools := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if data, err := os.ReadFile(file); err != nil || string(data) != token {
					t.Errorf("토큰 파일 %q, %v", data, err)
				}
				_, _ = fmt.Fprint(w, `{"ok":true,"tools":[{"name":"read_issue","description":"","input_schema":{}}]}`)
			}))
			defer tools.Close()
			f := setup(t, scenario{CLI: "print", Stdout: stdout, Domains: []string{tools.Listener.Addr().String()}}, "claude-code", name, "tools: []", "tools: [read_issue]")
			f.config.PassEnv = []string{"AGENT_TEST_MODEL_KEY"}
			r := f.runner(t)
			if _, err := f.execute(t, r, job(r)); err != nil {
				t.Fatal(err)
			}
			cli := f.seen(t)
			if !strings.Contains(strings.Join(cli.Env, "\n"), "AGENT_TEST_MODEL_KEY=model") {
				t.Fatalf("CLI의 환경 변수를 받지 못함: %q", cli.Env)
			}
			for where, text := range map[string]string{"환경 변수": strings.Join(cli.Env, "\n"), "인자": strings.Join(cli.Args, "\n"), "표준 입력": cli.Stdin} {
				if strings.Contains(text, token) || strings.Contains(text, file) {
					t.Errorf("%s에 토큰이나 토큰 파일의 경로가 있음\n%s", where, text)
				}
			}
		})
	}
}
