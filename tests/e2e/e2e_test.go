//go:build integration

// Package e2e는 이벤트 하나가 관문, 디스패처, 워크플로, 워커, 게시기를 거쳐 실행 기록으로 남고 대사가 맞는지 본다.
package e2e

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/trace/noop"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/proto"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/codec"
	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/handler/example"
	"github.com/ai-workkit/bot-runtime/inbox"
	"github.com/ai-workkit/bot-runtime/internal/testenv"
	"github.com/ai-workkit/bot-runtime/model"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/worker/agent"
	"github.com/ai-workkit/bot-runtime/worker/declarative"
)

const (
	repository = "example-org/example-repo"
	patience   = time.Minute
	settings   = `{"slack_apps": {"chat": "A0CHAT", "notify": "A0NOTIFY"}, "values": {
"doc_answer_rooms": ["C0DOC"], "code_research_rooms": ["C0CODE"], "deploy_report_room": ["C0REPORT"],
"deploy_config_repositories": ["example-org/example-repo"], "pr_size_repositories": ["example-org/example-repo"], "work_bot_rooms": ["C0WORK"]}}`
	// 가짜 bot-guard다. 에이전트 CLI와 모델을 부르지 않고, 도구 서버를 넘겨받았을 때만 답한다.
	launcher = `#!/bin/sh
cat >/dev/null
case "$*" in *'--mcp-config {"mcpServers":{"bot-guard":'*) ;; *) exit 1 ;; esac
echo '{"type":"system","subtype":"init","mcp_servers":[{"name":"bot-guard","status":"connected"}]}'
echo '{"type":"result","is_error":false,"result":"답","modelUsage":{"example-model":{"inputTokens":100,"outputTokens":20}}}'
`
)

type deployVerify struct{}

func (deployVerify) Handle(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
	runrecord.Set(ctx, map[string]any{"bot.deploy.checked_services": 3})
	out, err := t.NewOutput(task.Result{Body: "배포 확인"})
	return out, nil, err
}

type answer struct{}

func (answer) Generate(context.Context, model.Request) (model.Response, error) {
	return model.Response{Text: "답", Stop: model.StopEnd, Usage: model.Usage{InputTokens: 100, OutputTokens: 10}}, nil
}

// span은 수신기가 받은 span 하나다.
type span struct {
	name, trace string
	root        bool
	start       time.Time
	attrs       map[string]string
}

// langfuse는 OTLP를 받아 두고 대사와 확인 이미지가 읽는 API로 돌려주는 가짜 Langfuse다.
type langfuse struct {
	mu     sync.Mutex
	spans  []span
	hidden string // 이 이름의 trace 하나를 잃어버린 것처럼 답한다
}

func newLangfuse(t *testing.T) (*langfuse, string) {
	t.Helper()
	l := new(langfuse)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/traces", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var batch collector.ExportTraceServiceRequest
		if err == nil {
			err = proto.Unmarshal(body, &batch)
		}
		if err != nil {
			t.Errorf("OTLP 요청을 읽지 못함: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		l.add(&batch)
	})
	mux.HandleFunc("GET /api/public/v2/observations", func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := r.BasicAuth(); user != "public" || password != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		from, fromErr := time.Parse(time.RFC3339, r.URL.Query().Get("fromStartTime"))
		to, toErr := time.Parse(time.RFC3339, r.URL.Query().Get("toStartTime"))
		if fromErr != nil || toErr != nil || r.URL.Query().Get("isRootObservation") != "true" {
			t.Errorf("모르는 조회 %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data := []map[string]any{}
		for _, s := range l.roots("") {
			if !s.start.Before(from) && s.start.Before(to) {
				data = append(data, map[string]any{"traceId": s.trace, "traceName": s.attrs["langfuse.trace.name"], "startTime": s.start})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "meta": map[string]any{}})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return l, server.URL
}

func (l *langfuse) add(batch *collector.ExportTraceServiceRequest) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, resource := range batch.ResourceSpans {
		for _, scope := range resource.ScopeSpans {
			for _, s := range scope.Spans {
				got := span{name: s.Name, trace: hex.EncodeToString(s.TraceId), root: len(s.ParentSpanId) == 0,
					start: time.Unix(0, int64(s.StartTimeUnixNano)).UTC(), attrs: map[string]string{}} //nolint:gosec // 지금 시각이라 넘치지 않는다
				for _, a := range s.Attributes {
					got.attrs[a.Key] = text(a.Value)
				}
				l.spans = append(l.spans, got)
			}
		}
	}
}

func text(v *common.AnyValue) string {
	switch v.Value.(type) {
	case *common.AnyValue_IntValue:
		return fmt.Sprint(v.GetIntValue())
	case *common.AnyValue_BoolValue:
		return fmt.Sprint(v.GetBoolValue())
	}
	return v.GetStringValue()
}

// roots는 bot의 실행 기록이다. bot이 비면 숨긴 것을 뺀 모든 루트다.
func (l *langfuse) roots(bot string) []span {
	l.mu.Lock()
	defer l.mu.Unlock()
	var found []span
	hidden := l.hidden
	for _, s := range l.spans {
		name := s.attrs["langfuse.trace.name"]
		switch {
		case !s.root || bot != "" && name != bot:
		case bot == "" && hidden != "" && name == hidden:
			hidden = ""
		default:
			found = append(found, s)
		}
	}
	return found
}

func (l *langfuse) hide(bot string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hidden = bot
}

func (l *langfuse) children(trace string) []span {
	l.mu.Lock()
	defer l.mu.Unlock()
	var found []span
	for _, s := range l.spans {
		if s.trace == trace && !s.root {
			found = append(found, s)
		}
	}
	return found
}

func write(t *testing.T, file, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	return file
}

func edit(t *testing.T, file, old, replacement string) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil || strings.Count(string(data), old) != 1 {
		t.Fatalf("%s에 %q가 하나가 아님: %v", file, old, err)
	}
	write(t, file, strings.Replace(string(data), old, replacement, 1))
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(patience); !done(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s 안에 되지 않음: %s", patience, what)
		}
	}
}

// chat은 Slack과 GitHub의 게시 요청을 세는 가짜 서버다.
type chat struct {
	mu              sync.Mutex
	slack, github   int
	direct, notices int      // 개인 메시지로 보낸 답(slack에도 든다), 그 대신 방에 남긴 한 줄
	texts           []string // Slack에 올린 글. "<방> <글>"
}

func (c *chat) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/chat.postMessage":
		var post struct{ Channel, Text string }
		if err := json.NewDecoder(r.Body).Decode(&post); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		c.texts = append(c.texts, post.Channel+" "+post.Text)
		switch {
		case post.Text == "개인 메시지로 보냄":
			c.notices++
		case post.Channel == "D0HUMAN":
			c.direct++
			fallthrough
		default:
			c.slack++
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"channel":%q,"ts":"1798000000.%06d"}`, post.Channel, c.slack+c.notices)
	case r.Method == http.MethodPost && r.URL.Path == "/api/conversations.open":
		_, _ = io.WriteString(w, `{"ok":true,"channel":{"id":"D0HUMAN"}}`)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
		c.github++
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":%d}`, 900+c.github)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (c *chat) posts() (slack, github int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.slack, c.github
}

func (c *chat) private() (direct, notices int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.direct, c.notices
}

// toServer는 운영 코드의 주소를 바꾸지 않고 요청을 가짜 서버로 보낸다.
type toServer struct{ url *url.URL }

func (s toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = s.url.Scheme, s.url.Host, ""
	return http.DefaultTransport.RoundTrip(r)
}

// stack은 실제 관문·기록 워커·워크플로 워커 프로세스와, 이 프로세스에서 도는 디스패처·활동 워커·게시기다.
type stack struct {
	bin, bots, settings, policies string
	budget                        string // 예산 설정 파일
	langfuse                      *langfuse
	env                           []string // 프로세스들이 쓰는 환경 변수
	db                            string
	temporal                      client.Client
	inbox                         *inbox.Store // 디스패처
	received, published           *inbox.Store // 관문, 게시기
	gateway                       string
	chat                          *chat
	publisher                     *http.Client // 게시기가 가짜 서버로 보내는 데 쓴다
	handlers                      map[string]handler.Handler
	builds                        int // 정의를 바꿔 다시 띄울 때마다 새 빌드 id를 쓴다
}

func newStack(t *testing.T) *stack {
	t.Helper()
	root := t.TempDir()
	s := &stack{handlers: map[string]handler.Handler{"pr-size": example.PRSize{}, "deploy-verify": deployVerify{}}, bin: filepath.Join(root, "bin"), bots: filepath.Join(root, "repo", "bots"), policies: filepath.Join(root, "policies"), budget: filepath.Join(root, "budget.yaml"),
		settings: write(t, filepath.Join(root, "settings.json"), settings)}
	build := exec.CommandContext(t.Context(), "go", "build", "-race", "-o", s.bin+"/", "./cmd/gateway", "./cmd/worker", "./cmd/reconcile-expect", "./cmd/botdef", "./tests/e2e/probe")
	build.Dir = "../.."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// 예시 정의 셋에, 관문의 이벤트로 실제 처리기가 도는 pr-size를 더한다
	for _, dir := range []string{"../../examples/bots", "../../handler/example/bots/pr-size"} {
		to := s.bots
		if filepath.Base(dir) == "pr-size" {
			to = filepath.Join(to, "pr-size")
		}
		if err := os.CopyFS(to, os.DirFS(dir)); err != nil {
			t.Fatal(err)
		}
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { // code-research의 도구 프록시
		_, _ = io.WriteString(w, `{"ok":true,"tools":[{"name":"read_pull_request","description":"PR","input_schema":{"type":"object"}}]}`)
	}))
	t.Cleanup(proxy.Close)
	write(t, filepath.Join(s.policies, "read-only-repo.toml"), "[network]\ndomains = [\""+proxy.Listener.Addr().String()+"\"]\n")
	write(t, filepath.Join(s.bin, "bot-guard"), launcher)

	var base string
	s.langfuse, base = newLangfuse(t)
	s.db = testenv.Postgres(t, "../../migrations")
	u, err := url.Parse(testenv.As(t, s.db, "bot_gateway"))
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password() // 역할마다 같은 비밀번호다
	secret := func(name, value string) string { return write(t, filepath.Join(root, "secrets", name), value) }
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	keyring := secret("keyring.json", `{"write":"a","keys":{"a":"`+key+`"}}`)
	options := testenv.TemporalOptions(t)
	s.env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
		"PGHOST=" + u.Hostname(), "PGPORT=" + u.Port(),
		"PGDATABASE=" + strings.TrimPrefix(u.Path, "/"), "PGSSLMODE=disable",
		"DATABASE_URL=" + testenv.As(t, s.db, "bot_dispatcher"), // reconcile-expect
		"GATEWAY_LISTEN=127.0.0.1:0", "GATEWAY_DATABASE_PASSWORD_FILE=" + secret("db", password),
		"GATEWAY_GITHUB_SECRET_FILE=" + secret("github", "hook-secret\n"), "GATEWAY_GITHUB_REPOS=" + repository,
		"GATEWAY_JIRA_SECRET_FILE=" + secret("jira", "jira-secret"), "GATEWAY_JIRA_SITE=example.atlassian.net", "GATEWAY_JIRA_PROJECTS=DEMO",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=" + base + "/v1/traces",
		"TEMPORAL_ADDRESS=" + options.HostPort, "TEMPORAL_NAMESPACE=" + options.Namespace, codec.KeyringFileEnv + "=" + keyring,
		"WORKER_TASK_QUEUE=" + runrecord.TaskQueue, "BOTS_DIR=" + s.bots,
		"LANGFUSE_BASE_URL=" + base, "LANGFUSE_PUBLIC_KEY=public", "LANGFUSE_SECRET_KEY=secret",
		"PROBE_GITHUB_SECRET_FILE=" + filepath.Join(root, "secrets", "github"), "PROBE_REPOSITORY=" + repository, "PROBE_BOT=pr-size",
		"WORKER_DATABASE_PASSWORD_FILE=" + filepath.Join(root, "secrets", "db"),
		"WORKER_BUDGET_FILE=" + write(t, s.budget, "max_steps_per_run: 10\nspike: {days: 7, multiplier: 3, min_tokens: 1000}\n"+
			"prices: [{provider: example-provider, name: example-model, input: 1, cache_read: 0.1, cache_write: 2, output: 5}]\n"),
		"WORKER_METRICS_ADDRESS=127.0.0.1:0",
	}
	s.chat = new(chat)
	fake := httptest.NewServer(s.chat)
	t.Cleanup(fake.Close)
	address, err := url.Parse(fake.URL)
	if err != nil {
		t.Fatal(err)
	}
	s.publisher = &http.Client{Transport: toServer{address}}
	payloads, err := codec.Load(keyring)
	if err != nil {
		t.Fatal(err)
	}
	if s.temporal, err = payloads.Dial(t.Context(), os.Getenv, options); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.temporal.Close)
	for store, role := range map[**inbox.Store]string{&s.received: "bot_gateway", &s.inbox: "bot_dispatcher", &s.published: "bot_publisher"} {
		if *store, err = inbox.Open(t.Context(), testenv.As(t, s.db, role)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup((*store).Close)
	}
	return s
}

// process는 bin의 프로그램을 띄우고 시작을 알리는 로그 줄을 돌려준다. stop은 정상 종료를 확인한다.
// 프로그램 이름이 곧 DB 역할이다. env는 공통 환경 변수에 덮어쓴다.
func (s *stack) process(t *testing.T, name, started string, env ...string) (line string, stop func()) {
	t.Helper()
	cmd := exec.Command(filepath.Join(s.bin, name))
	cmd.Env = append(append(slices.Clone(s.env), "PGUSER=bot_"+name), env...)
	output, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = cmd.Stderr // Temporal SDK의 기본 로거는 표준 출력에 쓴다
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines, read := make(chan string, 1), make(chan struct{})
	go func() {
		defer close(read)
		for scan := bufio.NewScanner(output); scan.Scan(); {
			_, _ = fmt.Fprintln(t.Output(), name+":", scan.Text())
			if strings.Contains(scan.Text(), started) {
				select {
				case lines <- scan.Text():
				default:
				}
			}
		}
	}()
	stop = sync.OnceFunc(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		<-read
		if err := cmd.Wait(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	})
	t.Cleanup(stop)
	select {
	case line = <-lines:
	case <-read:
		t.Fatalf("%s가 시작하지 않음", name)
	case <-time.After(patience):
		t.Fatalf("%s가 %s 안에 시작하지 않음", name, patience)
	}
	return line, stop
}

// run은 bin의 프로그램을 끝까지 실행하고 표준 출력을 돌려준다.
func (s *stack) run(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*patience)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.bin, name), args...)
	cmd.Env = append(slices.Clone(s.env), "PROBE_GATEWAY_URL="+s.gateway)
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = fmt.Errorf("%w: %s", err, exit.Stderr)
	}
	return string(out), err
}

// start는 지금 정의로 디스패처, 큐마다 활동 워커와 워크플로 워커, 게시기를 띄운다. 정의를 바꾸면 배포처럼 새 빌드로 모두 다시 띄운다.
func (s *stack) start(t *testing.T) (stop func()) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	s.builds++
	build := fmt.Sprintf("build-%d", s.builds)
	defs, err := dispatch.OpenDefinitions(s.bots, s.settings)
	if err != nil {
		t.Fatal(err)
	}
	list, _, err := botdef.Lint(s.bots)
	if err != nil {
		t.Fatal(err)
	}
	queues := map[string]string{}
	for _, def := range list {
		if queues[def.ID], err = def.Queue(); err != nil {
			t.Fatal(err)
		}
	}
	slots, err := budget.OpenSlots(t.Context(), testenv.As(t, s.db, "bot_worker"), declarative.Limits(s.bots))
	if err != nil {
		t.Fatal(err)
	}
	handlers, err := handler.New(s.bots, s.handlers)
	if err != nil {
		t.Fatal(err)
	}
	prices, err := budget.ReadConfig(s.budget)
	if err != nil {
		t.Fatal(err)
	}
	daily, err := budget.OpenDaily(t.Context(), testenv.As(t, s.db, "bot_worker"), prices, func(id string) (botdef.Budget, error) {
		at := slices.IndexFunc(list, func(d *botdef.Definition) bool { return d.ID == id })
		if at < 0 {
			return botdef.Budget{}, fmt.Errorf("정의에 없는 봇: %s", id)
		}
		return list[at].Budget, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(daily.Close)
	docs, err := declarative.New(declarative.Config{BotsDir: s.bots, Queue: queues["doc-answer"], Slots: slots, Daily: daily,
		Models: map[string]model.Client{"example-provider": answer{}}})
	if err != nil {
		t.Fatal(err)
	}
	agents, err := agent.New(agent.Config{BotsDir: s.bots, Launcher: filepath.Join(s.bin, "bot-guard"),
		PolicyDir: s.policies, WorkDir: t.TempDir(), Tracer: noop.NewTracerProvider().Tracer(""), Daily: daily})
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := dispatch.OpenBlocks(t.Context(), testenv.As(t, s.db, "bot_publisher"), log)
	if err != nil {
		t.Fatal(err)
	}
	once, err := publish.OpenOnce(t.Context(), testenv.As(t, s.db, "bot_publisher"))
	if err != nil {
		t.Fatal(err)
	}
	token := func() (string, error) { return "test-token", nil }
	publisher := &publish.Publisher{Index: defs.Index(), Inbox: s.published, Once: once, Allow: blocks.CheckApproval,
		GitHub: publish.NewGitHub(token, s.publisher),
		Slack:  map[string]*publish.Slack{"chat": publish.NewSlack(token, s.publisher), "notify": publish.NewSlack(token, s.publisher)}}
	var workers []worker.Worker
	begin := func(queue string, o worker.Options, register func(worker.Worker)) {
		w := worker.New(s.temporal, queue, o)
		register(w)
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		workers = append(workers, w)
	}
	begin(publish.TaskQueue, worker.Options{DisableWorkflowWorker: true}, func(w worker.Worker) { publisher.Register(w) })
	each := slices.Compact(slices.Sorted(func(yield func(string) bool) {
		for _, queue := range queues {
			if !yield(queue) {
				return
			}
		}
	}))
	var stops []func()
	for _, queue := range each {
		options, err := dispatch.WorkerOptions(list, queue, build)
		if err != nil {
			t.Fatal(err)
		}
		options.DisableWorkflowWorker = true
		begin(queue, options, func(w worker.Worker) {
			switch queue {
			case queues["doc-answer"]:
				docs.Register(w)
			case queues["code-research"]:
				agents.Register(w)
			default:
				handlers.Register(w)
			}
		})
		_, stopWorkflows := s.process(t, "worker", "Started Worker", "WORKER_MODE=workflow", "WORKER_TASK_QUEUE="+queue, "WORKER_BUILD_ID="+build)
		stops = append(stops, stopWorkflows)
		s.awaitVersion(t, queue, build)
	}
	ctx, cancel := context.WithCancel(t.Context())
	dispatched := make(chan error, 1)
	go func() {
		dispatched <- (&dispatch.Dispatcher{
			Index: defs.Index, Queue: func(bot string) (string, error) { return queues[bot], nil },
			Inbox: s.inbox, Temporal: s.temporal, Blocked: func(context.Context, string) bool { return false }, Log: log,
		}).Run(ctx)
	}()
	_, stopRecorder := s.process(t, "worker", "Started Worker")
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-dispatched; err != nil {
			t.Error(err)
		}
		for _, stopWorkflows := range stops {
			stopWorkflows()
		}
		for _, w := range workers {
			w.Stop()
		}
		stopRecorder()
		slots.Close()
		blocks.Close()
		once.Close()
	})
	t.Cleanup(stop)
	return stop
}

// awaitVersion은 queue의 워크플로와 활동을 build로 폴링할 때까지 기다리고 그 버전을 현재 버전으로 정한다.
func (s *stack) awaitVersion(t *testing.T, queue, build string) {
	t.Helper()
	for _, kind := range []enums.TaskQueueType{enums.TASK_QUEUE_TYPE_WORKFLOW, enums.TASK_QUEUE_TYPE_ACTIVITY} {
		waitFor(t, queue+"의 "+kind.String()+" 폴러", func() bool {
			d, err := s.temporal.DescribeTaskQueue(t.Context(), queue, kind)
			if err != nil {
				t.Fatal(err)
			}
			return slices.ContainsFunc(d.GetPollers(), func(p *taskqueue.PollerInfo) bool {
				return p.GetDeploymentOptions().GetBuildId() == build
			})
		})
	}
	waitFor(t, queue+"의 현재 버전", func() bool {
		_, err := s.temporal.WorkerDeploymentClient().GetHandle(queue).SetCurrentVersion(t.Context(), client.WorkerDeploymentSetCurrentVersionOptions{BuildID: build})
		return err == nil
	})
}

// put은 Slack과 push 이벤트를 관문이 저장한 것처럼 inbox에 넣는다.
func (s *stack) put(t *testing.T, r event.Received) {
	t.Helper()
	if got, err := s.received.Put(t.Context(), r); err != nil || got != inbox.Stored {
		t.Fatalf("Put = %q, %v", got, err)
	}
}

func mention(key, channel string) event.Received {
	return event.Received{Source: event.SourceSlack, App: "A0CHAT", Tenant: "T0", Type: "app_mention", DedupeKey: key,
		Body: fmt.Appendf(nil, `{"event":{"channel":%q,"ts":"1798000000.000100","text":"질문","user":"U0HUMAN"}}`, channel)}
}

func (s *stack) git(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", filepath.Dir(s.bots), "-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// settled는 예산 장부가 정산한 bot의 비용(10억분의 1 USD)과 토큰이다.
func (s *stack) settled(t *testing.T, bot string) (nano, tokens int64) {
	t.Helper()
	db, err := pgx.Connect(t.Context(), testenv.As(t, s.db, "bot_worker"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close(context.WithoutCancel(t.Context())) }()
	const query = "SELECT sum(cost_nano)::bigint, sum(tokens)::bigint FROM budget_call WHERE bot_id = $1 AND settled"
	if err := db.QueryRow(t.Context(), query, bot).Scan(&nano, &tokens); err != nil {
		t.Fatal(err)
	}
	return nano, tokens
}

func TestRecord_ReconcilesAndFollowsDefinitionVersion(t *testing.T) {
	s := newStack(t)
	s.git(t, "init", "-q")
	s.git(t, "add", ".")
	s.git(t, "commit", "-qm", "첫 정의")
	first := s.git(t, "rev-parse", "HEAD")
	day := time.Now().UTC().Format(time.DateOnly)

	line, stopGateway := s.process(t, "gateway", `"address"`)
	var started struct{ Address string }
	if err := json.Unmarshal([]byte(line), &started); err != nil {
		t.Fatal(err)
	}
	s.gateway = "http://" + started.Address
	stop := s.start(t)
	out, err := s.run(t, "probe")
	if err != nil || !strings.Contains(out, "pr-size의 실행 기록 1건 확인") {
		t.Fatalf("스모크 확인 %q, %v", out, err)
	}
	s.put(t, mention("Ev1", "C0DOC"))
	s.put(t, mention("Ev2", "C0CODE"))
	s.put(t, event.Received{Source: event.SourceGitHub, Tenant: "example-org", Type: "push", DedupeKey: "d-push",
		Body: []byte(`{"ref":"refs/heads/main","repository":{"full_name":"` + repository + `"}}`)})
	for _, bot := range []string{"doc-answer", "code-research", "deploy-verify"} {
		waitFor(t, bot+"의 기록", func() bool { return len(s.langfuse.roots(bot)) == 1 })
		if r := s.langfuse.roots(bot)[0]; r.attrs["bot.execution_status"] != "success" {
			t.Errorf("%s의 기록 %v", bot, r.attrs)
		}
	}
	if got := s.langfuse.roots("deploy-verify")[0].attrs["bot.deploy.checked_services"]; got != "3" {
		t.Errorf("처리기가 더한 속성 %q", got)
	}
	// pr-size의 댓글 하나와 두 멘션의 답. push는 게시할 자리가 없다
	if slack, github := s.chat.posts(); slack != 2 || github != 1 {
		t.Errorf("게시 Slack %d건, GitHub %d건", slack, github)
	}
	// 도구가 있는 에이전트가 무엇을 읽었는지 알 수 없어 code-research의 답만 요청자에게 간다
	if direct, notices := s.chat.private(); direct != 1 || notices != 1 {
		t.Errorf("개인 메시지 %d건, 방의 한 줄 %d건", direct, notices)
	}
	doc := s.langfuse.roots("doc-answer")[0]
	if steps := s.langfuse.children(doc.trace); len(steps) != 1 || steps[0].attrs["gen_ai.usage.input_tokens"] != "100" || doc.attrs["bot.config_hash"] == "" {
		t.Errorf("선언형 기록 %v, 단계 %+v", doc.attrs, steps)
	}
	// 에이전트의 비용은 예산 장부가 정산한 값과 같다
	code := s.langfuse.roots("code-research")[0]
	nano, tokens := s.settled(t, "code-research")
	want := fmt.Sprintf(`{"total":%v}`, float64(nano)/1e9)
	if steps := s.langfuse.children(code.trace); len(steps) != 1 || nano == 0 || tokens != 120 || steps[0].attrs["langfuse.observation.cost_details"] != want ||
		steps[0].attrs["gen_ai.usage.input_tokens"] != "100" || steps[0].attrs["gen_ai.usage.output_tokens"] != "20" {
		t.Errorf("에이전트의 단계 %+v, 장부의 비용 %s, 토큰 %d", steps, want, tokens)
	}

	stop()
	version := func() string {
		t.Helper()
		v, err := botdef.Version(filepath.Join(s.bots, "pr-size"))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	old := version()
	edit(t, filepath.Join(s.bots, "pr-size", "bot.yaml"), "max_chars: 200", "max_chars: 300")
	s.git(t, "commit", "-qam", "바꾼 정의")
	s.start(t)
	if out, err := s.run(t, "probe"); err != nil {
		t.Fatalf("정의를 바꾼 뒤의 스모크 확인 %q, %v", out, err)
	}
	runs := s.langfuse.roots("pr-size")
	slices.SortFunc(runs, func(a, b span) int { return a.start.Compare(b.start) })
	if len(runs) != 2 || runs[0].attrs["bot.version"] != old || runs[1].attrs["bot.version"] != version() || old == version() {
		t.Errorf("기록된 버전 %+v, 기대값 %s, %s", runs, old, version())
	}
	for i, want := range []string{first, s.git(t, "rev-parse", "HEAD")} {
		got, err := s.run(t, "botdef", "locate", filepath.Join(s.bots, "pr-size"), runs[i].attrs["bot.version"])
		if err != nil || strings.TrimSpace(got) != want {
			t.Errorf("실행 %d의 정의 커밋 %q, %v. 기대값 %s", i, got, err, want)
		}
	}

	stopGateway() // 관문은 멈출 때 남은 수를 저장한다
	if today := time.Now().UTC().Format(time.DateOnly); today != day {
		t.Fatalf("테스트 중에 날짜가 %s에서 %s로 바뀜. 다시 실행", day, today)
	}
	check := func() (string, error) { return s.run(t, "reconcile-expect", "-bots", s.bots, "-day", day, "-check") }
	s.waitClosed(t, 5)
	if out, err := check(); err != nil || !strings.Contains(out, "대사 불일치 0건") {
		t.Errorf("대사 %q, %v", out, err)
	}
	s.langfuse.hide("code-research")
	if out, err := check(); err == nil || !strings.Contains(out, "bot=code-research calls=1 traces=0") {
		t.Errorf("기록 하나가 없을 때의 대사 %q, %v", out, err)
	}
}

// waitClosed는 끝난 실행 n개가 Temporal의 목록에 보일 때까지 기다린다. 목록은 조금 늦게 바뀐다.
func (s *stack) waitClosed(t *testing.T, n int64) {
	t.Helper()
	waitFor(t, "실행 목록", func() bool {
		r, err := s.temporal.CountWorkflow(t.Context(), &workflowservice.CountWorkflowExecutionsRequest{Query: `ExecutionStatus = "Completed"`})
		if err != nil {
			t.Fatal(err)
		}
		return r.GetCount() == n
	})
}
