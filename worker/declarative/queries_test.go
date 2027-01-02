package declarative

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/model"
	"github.com/ai-workkit/bot-runtime/registry"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/wltoken"
	"github.com/ai-workkit/bot-runtime/worker/declarative/guardproxy"
)

const (
	exampleConfig = "../../examples/proxy/ontology-queries.toml"
	searchPath    = "/v1/queries/search"
)

// 테스트 바이너리가 가짜 bot-guard도 된다. BOT_GUARD에 실제 실행 파일의 절대 경로를 넣으면 그것으로 돈다.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "proxy" {
		if len(os.Args) != 6 || os.Args[2] != "--config" || os.Args[4] != "--listen" {
			os.Exit(125) // 테스트를 실행하면 자기 자신을 되풀이해 띄운다
		}
		os.Exit(fakeProxy(os.Args[3], os.Args[5]))
	}
	os.Exit(m.Run())
}

// launched는 가짜 프록시가 받은 것이다. 실행별 디렉터리의 바깥에 적어 실행이 끝난 뒤에도 남는다.
type launched struct {
	Args, Env []string
	Dir       string
	PID       int
	Modes     map[string]string
}

// fakeProxy는 bot-guard proxy처럼 설정의 도구만 받아 호출마다 토큰 파일을 읽고 상류를 부른다.
func fakeProxy(configFile, socket string) int {
	var config struct {
		Version   int
		Upstreams map[string]struct {
			BaseURL   string `toml:"base_url"`
			TokenFile string `toml:"token_file"`
		} `toml:"upstreams"`
		Tools []struct {
			Name, Description, Upstream, Path string
			Args                              map[string]any
		} `toml:"tools"`
	}
	if _, err := toml.DecodeFile(configFile, &config); err != nil || len(config.Tools) == 0 {
		_, _ = fmt.Fprintln(os.Stderr, "bot-guard: refused: config_tool: 설정이 틀림")
		return 125
	}
	dir := filepath.Dir(configFile)
	seen := launched{Args: os.Args, Env: os.Environ(), Dir: dir, PID: os.Getpid(), Modes: map[string]string{}}
	for _, file := range []string{dir, configFile, config.Upstreams["ontology"].TokenFile} {
		info, err := os.Stat(file)
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "bot-guard: refused: token_unavailable: 파일이 없음")
			return 125
		}
		seen.Modes[filepath.Base(file)] = info.Mode().Perm().String()
	}
	seen.Modes["dir"] = seen.Modes[filepath.Base(dir)]
	data, err := json.Marshal(seen)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(dir), "launched.json"), data, 0o600); err != nil {
		panic(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		panic(err)
	}
	_, _ = fmt.Fprintln(os.Stderr, "bot-guard: proxy: listening "+socket)
	refuse := func(w http.ResponseWriter, status int, code string, upstream int) {
		w.WriteHeader(status)
		_ = json.MarshalWrite(w, map[string]any{"ok": false, "error": map[string]any{"code": code, "status": upstream}})
	}
	err = http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			list := []map[string]any{}
			for _, t := range config.Tools {
				list = append(list, map[string]any{"name": t.Name, "description": t.Description, "input_schema": map[string]any{"type": "object"}})
			}
			_ = json.MarshalWrite(w, map[string]any{"ok": true, "tools": list})
			return
		}
		var call struct {
			Tool string                    `json:"tool"`
			Args map[string]jsontext.Value `json:"args"`
		}
		if err := json.UnmarshalRead(r.Body, &call); err != nil {
			refuse(w, http.StatusBadRequest, "bad_request", 0)
			return
		}
		for _, t := range config.Tools {
			if t.Name != call.Tool {
				continue
			}
			path := t.Path
			for name, value := range call.Args {
				path = strings.Replace(path, "{"+name+"}", strings.Trim(string(value), `"`), 1)
			}
			if strings.Contains(path, "{") {
				refuse(w, http.StatusForbidden, "bad_args", 0)
				return
			}
			token, err := os.ReadFile(config.Upstreams[t.Upstream].TokenFile)
			if err != nil {
				refuse(w, http.StatusServiceUnavailable, "token_unavailable", 0)
				return
			}
			method, body := http.MethodGet, []byte(nil)
			if path == searchPath { // 검색만 인자를 본문에 담아 POST로 보낸다
				if method = http.MethodPost; len(call.Args) != len(t.Args) {
					refuse(w, http.StatusForbidden, "bad_args", 0)
					return
				}
				if body, err = json.Marshal(call.Args); err != nil {
					panic(err)
				}
			}
			req, err := http.NewRequest(method, config.Upstreams[t.Upstream].BaseURL+path, bytes.NewReader(body))
			if err != nil {
				panic(err)
			}
			req.Header.Set("Authorization", "Bearer "+string(token))
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				refuse(w, http.StatusBadGateway, "upstream_unreachable", 0)
				return
			}
			defer func() { _ = res.Body.Close() }()
			answer, err := io.ReadAll(res.Body)
			if err != nil {
				panic(err)
			}
			if res.StatusCode != http.StatusOK {
				refuse(w, http.StatusBadGateway, "upstream_status", res.StatusCode)
				return
			}
			_ = json.MarshalWrite(w, map[string]any{"ok": true, "body": string(answer)})
			return
		}
		refuse(w, http.StatusForbidden, "unknown_tool", 0)
	}))
	panic(err)
}

// ontology는 토큰을 실제 검증기로 보고 queries에 있는 질의만 받는 가짜 온톨로지다.
type ontology struct {
	signer   *wltoken.Signer
	verifier *wltoken.Verifier
	dir      string // 실행별 디렉터리의 상위
	config   string // 상류를 가짜로 바꾼 examples/proxy/ontology-queries.toml

	mu     sync.Mutex
	asked  []string // 200으로 답한 요청
	tokens []string // 발급한 토큰
}

func newOntology(t *testing.T, answer string) *ontology {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	o := new(ontology)
	if o.signer, err = wltoken.NewSigner([]byte(base64.StdEncoding.EncodeToString(private)), reg); err != nil {
		t.Fatal(err)
	}
	verifier, err := wltoken.NewVerifier(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public}), wltoken.Audience)
	if err != nil {
		t.Fatal(err)
	}
	o.verifier = verifier
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		claims, err := verifier.Verify(token, time.Now())
		name, ok := strings.CutPrefix(r.URL.Path, "/v1/queries/")
		method, asked := http.MethodGet, r.URL.RequestURI()
		if r.URL.Path == searchPath {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			method, asked = http.MethodPost, asked+" "+string(body)
		}
		switch {
		case err != nil || claims.CheckBot("doc-bot") != nil:
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method != method || !ok || claims.Scope != wltoken.ScopeQuery || !slices.Contains(claims.Queries, name):
			w.WriteHeader(http.StatusForbidden)
		default:
			o.mu.Lock()
			o.asked = append(o.asked, asked)
			o.mu.Unlock()
			_, _ = io.WriteString(w, answer)
		}
	}))
	t.Cleanup(server.Close)
	if o.dir, err = os.MkdirTemp("/tmp", "rt"); err != nil { // t.TempDir()은 유닉스 소켓의 경로로 쓰기에 길다
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(o.dir); err != nil {
			t.Error(err)
		}
	})
	example, err := os.ReadFile(exampleConfig)
	if err != nil {
		t.Fatal(err)
	}
	o.config = filepath.Join(t.TempDir(), "queries.toml")
	write(t, o.config, strings.Replace(string(example), "https://ontology.example.com", server.URL, 1))
	return o
}

func (o *ontology) launcher(t *testing.T) *guardproxy.Launcher {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	l, err := guardproxy.NewLauncher(cmp.Or(os.Getenv("BOT_GUARD"), self), o.config, o.dir)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// mint는 디스패처가 발급하는 것과 같은 query 토큰을 준다.
func (o *ontology) mint(t *testing.T, dir string) func(context.Context, task.Task) (wltoken.Token, error) {
	return func(_ context.Context, job task.Task) (wltoken.Token, error) {
		defs, _, err := botdef.Lint(dir)
		if err != nil {
			t.Error(err)
		}
		token, err := o.signer.Mint(wltoken.Request{
			Task: job, Bot: defs[0], Version: job.BotVersion, Scope: wltoken.ScopeQuery, StartedAt: time.Now(),
		}, time.Now())
		o.tokens = append(o.tokens, token.Compact())
		return token, err
	}
}

// logs는 활동이 남긴 로그다.
type logs struct{ lines []string }

func (l *logs) add(msg string, kv []any)    { l.lines = append(l.lines, msg+" "+fmt.Sprint(kv...)) }
func (l *logs) Debug(msg string, kv ...any) { l.add(msg, kv) }
func (l *logs) Info(msg string, kv ...any)  { l.add(msg, kv) }
func (l *logs) Warn(msg string, kv ...any)  { l.add(msg, kv) }
func (l *logs) Error(msg string, kv ...any) { l.add(msg, kv) }

// ask는 질의를 쓰는 정의를 활동으로 한 번 실행한다. 둘째 값은 이력에 남는 결과나 오류와 로그의 글이다.
func (o *ontology) ask(t *testing.T, dir, shared string, m model.Client, q *Queries) (Result, string, error) {
	t.Helper()
	runner, err := New(Config{
		BotsDir: dir, Queue: queue, Models: map[string]model.Client{"anthropic": m}, ToolProxy: shared,
		Queries: q, Slots: new(held), Daily: new(meter),
	})
	if err != nil {
		t.Fatal(err)
	}
	var suite testsuite.WorkflowTestSuite
	log := new(logs)
	suite.SetLogger(log)
	env := suite.NewTestActivityEnvironment()
	runner.Register(env)
	value, err := env.ExecuteActivity(ActivityName, "holder-1", job(t, dir))
	written := strings.Join(log.lines, "\n")
	if err != nil {
		return Result{}, written + fmt.Sprintf("%+v", err), err
	}
	var raw jsontext.Value
	if err := value.Get(&raw); err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result, written + string(raw), nil
}

func asks(name, args string) func() (model.Response, error) {
	return func() (model.Response, error) {
		return model.Response{Stop: model.StopToolUse, Usage: model.Usage{InputTokens: 100, OutputTokens: 10},
			ToolCalls: []model.ToolCall{{ID: "call-" + name, Name: name, Args: jsontext.Value(args)}}}, nil
	}
}

const twoEndpoints = `{"objects":[{"type":"Endpoint","id":"endpoint:api/GET /orders/{id}","observed_at":"2026-12-25T03:00:00Z","stale":false,"properties":{"slow_hours_14d":61}},` +
	`{"type":"Endpoint","id":"endpoint:api/GET /carts","observed_at":"2026-12-25T03:00:00Z","stale":false,"properties":{"slow_hours_14d":50}}],"next":""}`

// 정의에 적은 질의만 온톨로지에 닿고, 돌려준 객체가 모두 근거가 된다.
// 토큰은 프록시의 파일에만 있고 실행이 끝나면 프록시와 함께 없어진다.
func TestRun_StoredQueries(t *testing.T) {
	o := newOntology(t, twoEndpoints)
	dir := bots(t, "tools: [read_issue]", "tools: [slow_endpoints, read_issue]")
	shared, called := proxy(t, `{"node_id":"I_1"}`)
	m := &script{replies: []func() (model.Response, error){
		asks("slow_endpoints", `{"min_hours":48}`), asks("board_issues", `{"team":"web"}`), calls("read_issue"), says("답"),
	}}
	t.Setenv("DECLARATIVE_TEST_SECRET", "worker-secret")
	got, written, err := o.ask(t, dir, shared, m, &Queries{Proxy: o.launcher(t), Token: o.mint(t, dir)})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/v1/queries/slow-endpoints?min_hours=48"}; !slices.Equal(o.asked, want) {
		t.Errorf("온톨로지가 답한 요청 %q, 기대값 %q", o.asked, want)
	}
	if len(*called) != 1 || got.Usage.RefusedCalls != 1 {
		t.Errorf("함께 쓰는 프록시가 받은 호출 %q, 거부 %d번", *called, got.Usage.RefusedCalls)
	}
	refs := []string{"endpoint:api/GET /orders/{id}", "endpoint:api/GET /carts", "issue:I_1"}
	if !slices.Equal(got.Output.EvidenceRefs, refs) || !got.Output.EvidenceComplete {
		t.Errorf("근거 %q, 모두 모음 %t", got.Output.EvidenceRefs, got.Output.EvidenceComplete)
	}
	if text := m.requests[1].Messages[2].Results[0].Text; text != twoEndpoints {
		t.Errorf("모델이 받은 결과 %q", text)
	}

	if len(o.tokens) != 1 {
		t.Fatalf("토큰 %d개", len(o.tokens))
	}
	requests, err := json.Marshal(m.requests)
	if err != nil {
		t.Fatal(err)
	}
	seen := o.launched(t)
	places := map[string]string{"모델 요청": string(requests), "결과와 로그": written, "프록시의 인자": strings.Join(seen.Args, "\n"), "프록시의 환경 변수": strings.Join(seen.Env, "\n")}
	for where, text := range places {
		if strings.Contains(text, o.tokens[0]) {
			t.Errorf("%s에 토큰이 있음", where)
		}
	}
	if strings.Contains(places["프록시의 환경 변수"], "worker-secret") {
		t.Errorf("워커의 환경 변수가 프록시에 넘어감: %q", seen.Env)
	}
	if seen.Dir != "" && (seen.Modes["dir"] != "-rwx------" || seen.Modes["token"] != "-rw-------") {
		t.Errorf("권한 %v", seen.Modes)
	}
	o.wantClean(t)
	if seen.PID != 0 && !errors.Is(syscall.Kill(seen.PID, 0), syscall.ESRCH) {
		t.Error("실행이 끝났는데 프록시가 남음")
	}
}

// launched는 가짜 프록시가 받은 것이다. 실제 bot-guard로 돌리면 빈 값이다.
func (o *ontology) launched(t *testing.T) (seen launched) {
	t.Helper()
	if os.Getenv("BOT_GUARD") != "" {
		return seen
	}
	data, err := os.ReadFile(filepath.Join(o.dir, "launched.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &seen); err != nil {
		t.Fatal(err)
	}
	return seen
}

// wantClean은 실행별 디렉터리가 남지 않았는지 본다.
func (o *ontology) wantClean(t *testing.T) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(o.dir, "q-*"))
	if err != nil || len(left) > 0 {
		t.Errorf("남은 디렉터리 %q, %v", left, err)
	}
}

// 모델이 아니라 다른 코드가 프록시를 불러도 정의에 없는 질의는 나가지 않는다. 끝낸 프록시는 더 답하지 않는다.
func TestLauncher_OnlyGivenTools(t *testing.T) {
	o := newOntology(t, twoEndpoints)
	dir := bots(t, "tools: [read_issue]", "tools: [slow_endpoints]")
	token, err := o.mint(t, dir)(t.Context(), job(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	client, stop, err := o.launcher(t).Start(t.Context(), []string{"slow_endpoints"}, token.Compact())
	if err != nil {
		t.Fatal(err)
	}
	list, err := client.List(t.Context())
	if err != nil || len(list) != 1 || list[0].Name != "slow_endpoints" {
		t.Errorf("목록 %+v, %v", list, err)
	}
	var refused *guardproxy.Error
	if _, _, err := client.Call(t.Context(), "board_team", jsontext.Value(`{"team":"web"}`)); !errors.As(err, &refused) || refused.Code != "unknown_tool" {
		t.Errorf("정의에 없는 질의: %v", err)
	}
	if text, failed, err := client.Call(t.Context(), "slow_endpoints", jsontext.Value(`{"min_hours":1}`)); err != nil || failed || text != twoEndpoints {
		t.Errorf("%q %t %v", text, failed, err)
	}
	if err := stop(); err != nil {
		t.Error(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := client.List(ctx); err == nil {
		t.Error("끝낸 프록시가 답함")
	}
	o.wantClean(t)
}

// 프록시를 띄우지 못하면 모델을 부르지 않고 다시 시도한다. 질의 없이 답하면 자료가 없는 답이 정상 결과로 게시된다.
func TestRun_StoredQueriesUnavailable(t *testing.T) {
	const secret = "not-a-token.but.secret"
	for name, c := range map[string]struct {
		change func(o *ontology, q *Queries)
		want   string
	}{
		"토큰 없음": {func(_ *ontology, q *Queries) {
			q.Token = func(context.Context, task.Task) (wltoken.Token, error) { return wltoken.Token{}, wltoken.ErrRunOver }
		}, "실행 시간이 끝남"},
		"프록시의 거부": {func(o *ontology, _ *Queries) {
			data, err := os.ReadFile(o.config)
			if err != nil {
				t.Fatal(err)
			}
			write(t, o.config, strings.Replace(string(data), "version = 1", `version = "`+secret+`"`, 1))
		}, "프록시가 시작하지 않음"},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOntology(t, twoEndpoints)
			dir := bots(t, "tools: [read_issue]", "tools: [slow_endpoints]")
			q := &Queries{Token: o.mint(t, dir)}
			c.change(o, q)
			q.Proxy = o.launcher(t)
			m := &script{replies: []func() (model.Response, error){says("답")}}
			_, written, err := o.ask(t, dir, "", m, q)
			failed(t, err, ErrTypeTool, true)
			if !strings.Contains(err.Error(), c.want) || strings.Contains(written, secret) {
				t.Errorf("오류 %v", err)
			}
			if len(m.requests) > 0 {
				t.Error("질의 프록시 없이 모델을 부름")
			}
			o.wantClean(t)
		})
	}
}

// 온톨로지가 거부한 질의는 도구의 실패로 모델에 돌아가고 근거가 되지 않는다.
func TestRun_StoredQueryRefused(t *testing.T) {
	o := newOntology(t, twoEndpoints)
	dir := bots(t, "tools: [read_issue]", "tools: [slow_endpoints]")
	m := &script{replies: []func() (model.Response, error){asks("slow_endpoints", `{"min_hours":48}`), says("답")}}
	other := newOntology(t, "") // 다른 키로 서명한 토큰
	got, _, err := o.ask(t, dir, "", m, &Queries{Proxy: o.launcher(t), Token: other.mint(t, dir)})
	if err != nil {
		t.Fatal(err)
	}
	if r := m.requests[1].Messages[2].Results[0]; !r.IsError || !strings.Contains(r.Text, "upstream_status 401") || len(got.Output.EvidenceRefs) > 0 || len(o.asked) > 0 {
		t.Errorf("모델이 받은 결과 %+v, 근거 %q", r, got.Output.EvidenceRefs)
	}
}

func TestNew_RejectsQueryConfig(t *testing.T) {
	for name, c := range map[string]struct{ old, replacement, want string }{
		"설정에 없는 도구": {`name = "slow_endpoints"`, `name = "slow"`, "도구 slow_endpoints가 없음"},
		"다른 질의":     {"/v1/queries/slow-endpoints?", "/v1/queries/board-team?", "질의 slow-endpoints를 부르지 않음"},
		"상류가 둘":     {"[upstreams.ontology]", "[upstreams.other]\nbase_url = \"https://other.example.com\"\n[upstreams.ontology]", "상류는 하나"},
		"TOML이 아님":  {"version = 1", "version = secret-value", "프록시 설정이 아님"},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOntology(t, "")
			data, err := os.ReadFile(o.config)
			if err != nil {
				t.Fatal(err)
			}
			write(t, o.config, strings.Replace(string(data), c.old, c.replacement, 1))
			launcher, err := guardproxy.NewLauncher("/bot-guard", o.config, o.dir)
			if err == nil {
				_, err = New(Config{BotsDir: bots(t, "tools: [read_issue]", "tools: [slow_endpoints]"), Queue: queue, Daily: new(meter),
					Models: map[string]model.Client{"anthropic": new(script)}, Queries: &Queries{Proxy: launcher}})
			}
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "secret-value") {
				t.Errorf("오류 %v, 기대값 %s", err, c.want)
			}
		})
	}
}

// 등록부의 질의마다 설정 예시에 같은 질의를 부르는 도구가 있고, 결과의 객체를 읽는 법이 있다.
func TestStoredQueries_Registered(t *testing.T) {
	reg, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	example, err := guardproxy.NewLauncher("/bot-guard", exampleConfig, "/tmp")
	if err != nil {
		t.Fatal(err)
	}
	queries := 0
	for name, tool := range reg.Tools {
		if tool.OntologyQuery == "" {
			continue
		}
		queries++
		if err := example.Check(name, tool.OntologyQuery); err != nil {
			t.Error(err)
		}
		answer := twoEndpoints
		if tool.OntologyQuery == "search" {
			answer = twoFound
		}
		var e evidence
		if e.add(name, answer); e.unknown || len(e.refs) != 2 {
			t.Errorf("%s의 결과에서 읽은 객체 %+v", name, e)
		}
	}
	if queries != 6 {
		t.Errorf("질의 %d개", queries)
	}
}

func TestEvidence_Queries(t *testing.T) {
	list := func(from, to int) string {
		var ids []string
		for i := from; i < to; i++ {
			ids = append(ids, fmt.Sprintf(`{"id":"issue:I_%d"}`, i))
		}
		return `{"objects":[` + strings.Join(ids, ",") + `],"next":""}`
	}
	for name, c := range map[string]struct {
		results  []string
		refs     int
		complete bool
	}{
		"빈 결과":         {[]string{`{"objects":[],"next":""}`}, 0, true},
		"100개":         {[]string{list(0, 100), list(50, 100)}, 100, true},
		"합쳐서 101개":     {[]string{list(0, 100), list(100, 101)}, 100, false},
		"objects가 없음":  {[]string{`{"next":""}`}, 0, false},
		"next가 없음":     {[]string{`{"objects":[]}`}, 0, false},
		"다음 쪽이 있음":     {[]string{`{"objects":[{"id":"issue:I_1"}],"next":"abc"}`}, 0, false},
		"id가 없는 객체":    {[]string{`{"objects":[{"id":"issue:I_1"},{"type":"Issue"}],"next":""}`}, 0, false},
		"근거로 적지 못할 id": {[]string{`{"objects":[{"id":"issue:` + strings.Repeat("a", 1024) + `"}],"next":""}`}, 0, false},
		"잘린 결과":        {[]string{list(0, 3) + "\n(전체 9바이트 가운데 앞부분)"}, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			var e evidence
			for _, r := range c.results {
				e.add("board_issues", r)
			}
			if len(e.refs) != c.refs || e.unknown == c.complete {
				t.Errorf("근거 %d개, 모름 %t", len(e.refs), e.unknown)
			}
		})
	}
}

const twoFound = `{"results":[{"type":"Issue","id":"issue:I_1","title":"결제 오류가 남"},{"type":"Doc","id":"doc:github/acme/wiki/결제 안내.md","title":""}],"more":false,"index":"ok"}`

// 검색은 인자를 본문으로 보내고, 찾은 객체가 모두 근거가 된다.
func TestRun_Search(t *testing.T) {
	o := newOntology(t, twoFound)
	dir := bots(t, "tools: [read_issue]", "tools: [ontology_search]")
	m := &script{replies: []func() (model.Response, error){
		asks("ontology_search", `{"text":"결제 오류","types":["Issue","Doc"],"limit":20}`), says("답"),
	}}
	got, written, err := o.ask(t, dir, "", m, &Queries{Proxy: o.launcher(t), Token: o.mint(t, dir)})
	if err != nil {
		t.Fatal(err)
	}
	if len(o.asked) != 1 {
		t.Fatalf("온톨로지가 답한 요청 %q", o.asked)
	}
	path, body, _ := strings.Cut(o.asked[0], " ")
	var sent struct {
		Text  string
		Types []string
		Limit int
	}
	if err := json.Unmarshal([]byte(body), &sent, json.RejectUnknownMembers(true), json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	if path != searchPath || sent.Text != "결제 오류" || !slices.Equal(sent.Types, []string{"Issue", "Doc"}) || sent.Limit != 20 {
		t.Errorf("보낸 요청 %q", o.asked[0])
	}
	if refs := []string{"issue:I_1", "doc:github/acme/wiki/결제 안내.md"}; !slices.Equal(got.Output.EvidenceRefs, refs) || !got.Output.EvidenceComplete {
		t.Errorf("근거 %q, 모두 모음 %t", got.Output.EvidenceRefs, got.Output.EvidenceComplete)
	}
	if strings.Contains(written, "결제 오류") || strings.Contains(written, "근거를 다 모으지 못함") {
		t.Errorf("결과와 로그 %s", written)
	}
}

// 검색을 적지 않은 정의의 토큰과 프록시로는 검색이 나가지 않는다.
func TestRun_SearchNotInDefinition(t *testing.T) {
	o := newOntology(t, twoFound)
	dir := bots(t, "tools: [read_issue]", "tools: [board_team]")
	m := &script{replies: []func() (model.Response, error){
		asks("ontology_search", `{"text":"결제","types":["Issue"],"limit":1}`), says("답"),
	}}
	got, _, err := o.ask(t, dir, "", m, &Queries{Proxy: o.launcher(t), Token: o.mint(t, dir)})
	if err != nil {
		t.Fatal(err)
	}
	if len(o.asked) > 0 || got.Usage.RefusedCalls != 1 {
		t.Errorf("온톨로지가 답한 요청 %q, 거부 %d번", o.asked, got.Usage.RefusedCalls)
	}
	claims, err := o.verifier.Verify(o.tokens[0], time.Now())
	if err != nil || !slices.Equal(claims.Queries, []string{"board-team"}) {
		t.Errorf("토큰의 질의 %q, %v", claims.Queries, err)
	}
}

// 응답의 모양을 모르면 근거를 하나도 적지 않고 까닭을 로그에 남긴다. 로그에 결과의 글은 없다.
func TestRun_SearchUnknownShape(t *testing.T) {
	o := newOntology(t, `{"results":[{"type":"Issue","id":"issue:I_1","title":"비밀 제목"}],"more":false}`)
	dir := bots(t, "tools: [read_issue]", "tools: [ontology_search]")
	m := &script{replies: []func() (model.Response, error){asks("ontology_search", `{"text":"결제","types":["Issue"],"limit":1}`), says("답")}}
	got, written, err := o.ask(t, dir, "", m, &Queries{Proxy: o.launcher(t), Token: o.mint(t, dir)})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Output.EvidenceRefs) > 0 || got.Output.EvidenceComplete {
		t.Errorf("근거 %q, 모두 모음 %t", got.Output.EvidenceRefs, got.Output.EvidenceComplete)
	}
	if !strings.Contains(written, "근거를 다 모으지 못함") || !strings.Contains(written, "ontology_search: 모르는 응답 모양") || strings.Contains(written, "비밀 제목") {
		t.Errorf("결과와 로그 %s", written)
	}
}

func TestEvidence_Search(t *testing.T) {
	const one = `{"type":"Issue","id":"issue:I_1","title":"가"}`
	for name, c := range map[string]struct {
		result string
		refs   int
		why    string
	}{
		"결과 둘":          {twoFound, 2, ""},
		"빈 결과":          {`{"results":[],"more":false,"index":"ok"}`, 0, ""},
		"엔진이 멈춤":        {`{"results":[` + one + `],"more":false,"index":"unavailable"}`, 1, ""},
		"결과가 더 있음":      {`{"results":[` + one + `],"more":true,"index":"ok"}`, 1, "결과가 더 있음"},
		"저장된 질의의 모양":    {twoEndpoints, 0, "모르는 응답 모양"},
		"results가 없음":   {`{"more":false,"index":"ok"}`, 0, "모르는 응답 모양"},
		"results가 null": {`{"results":null,"more":false,"index":"ok"}`, 0, "모르는 응답 모양"},
		"more가 없음":      {`{"results":[` + one + `],"index":"ok"}`, 0, "모르는 응답 모양"},
		"index가 없음":     {`{"results":[` + one + `],"more":false}`, 0, "모르는 응답 모양"},
		"모르는 index":     {`{"results":[` + one + `],"more":false,"index":"partial"}`, 0, "모르는 응답 모양"},
		"모르는 필드":        {`{"results":[` + one + `],"more":false,"index":"ok","related":[{"id":"issue:I_2"}]}`, 0, "모르는 응답 모양"},
		"결과의 모르는 필드":    {`{"results":[{"type":"Issue","id":"issue:I_1","title":"가","parent":"issue:I_2"}],"more":false,"index":"ok"}`, 0, "모르는 응답 모양"},
		"id가 없음":        {`{"results":[` + one + `,{"type":"Issue","title":"나"}],"more":false,"index":"ok"}`, 0, "모르는 응답 모양"},
		"type이 없음":      {`{"results":[{"id":"issue:I_1","title":"가"}],"more":false,"index":"ok"}`, 0, "모르는 응답 모양"},
		"title이 없음":     {`{"results":[{"type":"Issue","id":"issue:I_1"}],"more":false,"index":"ok"}`, 0, "모르는 응답 모양"},
		"근거로 적지 못할 id":  {`{"results":[{"type":"Issue","id":"I_1","title":"가"}],"more":false,"index":"ok"}`, 0, "모르는 응답 모양"},
		"잘린 결과":         {twoFound + "\n(전체 9바이트 가운데 앞부분)", 0, "모르는 응답 모양"},
	} {
		t.Run(name, func(t *testing.T) {
			var e evidence
			e.add("ontology_search", c.result)
			var unread []string
			if c.why != "" {
				unread = []string{"ontology_search: " + c.why}
			}
			if len(e.refs) != c.refs || e.unknown != (c.why != "") || !slices.Equal(e.unread, unread) {
				t.Errorf("근거 %q, 모름 %t, 까닭 %q", e.refs, e.unknown, e.unread)
			}
		})
	}
}

// 디스패처가 다시 물어도 같은 거부로 답하면 실행도 다시 시도하지 않는다.
func TestRun_TokenRefusalIsFinal(t *testing.T) {
	for name, final := range map[string]bool{"켜지 않음": true, "정의를 아직 읽지 못함": false} {
		o := newOntology(t, twoEndpoints)
		dir := bots(t, "tools: [read_issue]", "tools: [slow_endpoints]")
		refusal := temporal.NewApplicationError("디스패처의 정의에 없음", "query_token_version")
		if final {
			refusal = temporal.NewNonRetryableApplicationError("켜지 않음", "query_token_unconfigured", nil)
		}
		_, _, err := o.ask(t, dir, "", new(script), &Queries{Proxy: o.launcher(t), Token: func(context.Context, task.Task) (wltoken.Token, error) {
			return wltoken.Token{}, refusal
		}})
		t.Run(name, func(t *testing.T) { failed(t, err, ErrTypeTool, !final) })
	}
}
