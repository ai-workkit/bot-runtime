//go:build integration

package chaos

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/codec"
	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/gateway"
	"github.com/ai-workkit/bot-runtime/inbox"
	"github.com/ai-workkit/bot-runtime/internal/testenv"
	"github.com/ai-workkit/bot-runtime/model"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/worker/declarative"
)

const (
	repository  = "example-org/example-repo"
	queue       = "domain-docs-team"
	buildID     = "chaos"
	concurrency = 2
	patience    = 5 * time.Minute // 게시기의 시도 하나는 서버가 3분 뒤에야 끝난 것으로 본다

	definition = `id: pr-answer
owner: docs-team
tier: domain
enabled: true
kind: declarative
triggers:
  - source: github
    events: [pull_request.opened]
    filter:
      repositories: [config.repositories]
prompt:
  file: prompt.md
models:
  - provider: example-provider
    name: example-model
    reasoning_effort: medium
tools: []
actions: []
output:
  publish: origin
  max_chars: 200
  link_hosts: []
data_scope: internal
budget:
  max_concurrency: 2
  max_runs_per_day: 100
  max_tokens_per_run: 100000
  timeout: 2m
  max_cost_per_day: 20
`
	prices = `max_steps_per_run: 10
spike: {days: 7, multiplier: 3, min_tokens: 1000000}
prices: [{provider: example-provider, name: example-model, input: 1, cache_read: 0.1, cache_write: 2, output: 5}]
`
	modelURL = "CHAOS_MODEL_URL" // 있으면 테스트 대신 활동 워커가 된다
)

func TestMain(m *testing.M) {
	if address := os.Getenv(modelURL); address != "" {
		if err := runBotWorker(context.Background(), address); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runBotWorker는 모델만 가짜인 선언형 활동 워커다. cmd/worker는 모델 주소를 바꿀 수 없다.
func runBotWorker(ctx context.Context, address string) error {
	payloads, err := codec.Load(os.Getenv(codec.KeyringFileEnv))
	if err != nil {
		return err
	}
	c, err := payloads.Dial(ctx, os.Getenv, client.Options{HostPort: os.Getenv("TEMPORAL_ADDRESS"), Namespace: os.Getenv("TEMPORAL_NAMESPACE")})
	if err != nil {
		return err
	}
	defer c.Close()
	bots, db := os.Getenv("BOTS_DIR"), os.Getenv("DATABASE_URL")
	defs, _, err := botdef.Lint(bots)
	if err != nil {
		return err
	}
	slots, err := budget.OpenSlots(ctx, db, declarative.Limits(bots))
	if err != nil {
		return err
	}
	defer slots.Close()
	config, err := budget.ReadConfig(os.Getenv("WORKER_BUDGET_FILE"))
	if err != nil {
		return err
	}
	daily, err := budget.OpenDaily(ctx, db, config, func(string) (botdef.Budget, error) { return defs[0].Budget, nil })
	if err != nil {
		return err
	}
	defer daily.Close()
	runner, err := declarative.New(declarative.Config{BotsDir: bots, Queue: queue, Slots: slots, Daily: daily,
		Models: map[string]model.Client{"example-provider": remoteModel(address)}})
	if err != nil {
		return err
	}
	options, err := dispatch.WorkerOptions(defs, queue, buildID)
	if err != nil {
		return err
	}
	options.DisableWorkflowWorker = true
	w := worker.New(c, queue, options)
	runner.Register(w)
	return w.Run(worker.InterruptCh())
}

// remoteModel은 테스트 프로세스의 가짜 모델을 부른다. 워커가 죽으면 연결이 끊겨 테스트가 안다.
type remoteModel string

func (m remoteModel) Generate(ctx context.Context, r model.Request) (model.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, string(m)+"/model", strings.NewReader(r.Messages[0].Text))
	if err != nil {
		return model.Response{}, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return model.Response{}, err
	}
	defer response.Body.Close() //nolint:errcheck // 읽기 전용
	if response.StatusCode != http.StatusOK {
		return model.Response{}, errors.New(response.Status)
	}
	return model.Response{Text: "답", Stop: model.StopEnd, Usage: model.Usage{InputTokens: 100, OutputTokens: 10}}, nil
}

// build는 운영과 같은 관문, 디스패처, 워커를 만든다.
func build(t *testing.T) (bin string) {
	t.Helper()
	bin = t.TempDir()
	cmd := exec.CommandContext(t.Context(), "go", "build", "-race", "-o", bin+"/", "./cmd/gateway", "./cmd/dispatcher", "./cmd/worker")
	cmd.Dir = "../.."
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return bin
}

// stack은 실제 관문·디스패처·워크플로 워커·기록 워커 프로세스와 활동 워커 프로세스, 이 프로세스에서 도는 게시기다.
type stack struct {
	bin, bots, settings string
	env                 []string
	world               *world
	postgres            *proxy // 프로세스와 게시기가 Postgres로 가는 길. 테스트의 conn은 거치지 않는다
	db                  string // postgres를 거치는 주소
	conn                *pgx.Conn
	temporal            client.Client
	gateway             string
	recorder            *process
	workflows           *process // 봇의 큐를 받는 워크플로 워커
	activities          *process // 봇의 큐를 받는 활동 워커
}

func newStack(t *testing.T, bin string, o client.Options) *stack {
	t.Helper()
	root := t.TempDir()
	file := func(name, text string) string {
		path := filepath.Join(root, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(text), 0o600)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	s := &stack{bin: bin, bots: filepath.Join(root, "bots"), world: newWorld(t)}
	direct := testenv.Postgres(t, "../../migrations")
	address, err := url.Parse(direct)
	if err != nil {
		t.Fatal(err)
	}
	s.postgres = &proxy{backend: address.Host, address: "127.0.0.1:0"}
	s.postgres.open(t)
	t.Cleanup(func() { s.postgres.cut(t) })
	address.Host = s.postgres.address
	s.db = address.String()
	file("bots/runtime.yaml", "max_total_concurrency: 64\ninternal_providers: []\n")
	file("bots/pr-answer/bot.yaml", definition)
	file("bots/pr-answer/prompt.md", "한 줄로 답한다.\n")
	s.settings = file("settings.json", `{"values": {"repositories": ["`+repository+`"]}}`)
	keyring := file("keyring.json", `{"write":"a","keys":{"a":"`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"}}`)
	u, err := url.Parse(testenv.As(t, s.db, "bot_worker"))
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password() // 역할마다 같은 비밀번호다
	secret := file("db", password)
	s.env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
		"PGHOST=" + u.Hostname(), "PGPORT=" + u.Port(), "PGDATABASE=" + strings.TrimPrefix(u.Path, "/"), "PGSSLMODE=disable",
		"TEMPORAL_ADDRESS=" + o.HostPort, "TEMPORAL_NAMESPACE=" + o.Namespace, codec.KeyringFileEnv + "=" + keyring,
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=" + s.world.url + "/v1/traces", "BOTS_DIR=" + s.bots,
		"GATEWAY_LISTEN=127.0.0.1:0", "GATEWAY_DATABASE_PASSWORD_FILE=" + secret,
		"GATEWAY_GITHUB_SECRET_FILE=" + file("github", "hook-secret"), "GATEWAY_GITHUB_REPOS=" + repository,
		"GATEWAY_JIRA_SECRET_FILE=" + file("jira", "jira-secret"), "GATEWAY_JIRA_SITE=example.atlassian.net", "GATEWAY_JIRA_PROJECTS=DEMO",
		"DISPATCHER_METRICS_ADDRESS=127.0.0.1:0", "WORKER_METRICS_ADDRESS=127.0.0.1:0",
		"WORKER_DATABASE_PASSWORD_FILE=" + secret, "WORKER_BUDGET_FILE=" + file("budget.yaml", prices), "WORKER_BUILD_ID=" + buildID,
	}
	if s.conn, err = pgx.Connect(t.Context(), direct); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.conn.Close(context.Background()) })
	payloads, err := codec.Load(keyring)
	if err != nil {
		t.Fatal(err)
	}
	if s.temporal, err = payloads.Dial(t.Context(), os.Getenv, o); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.temporal.Close)

	line := s.start(t, "gateway", `"address"`, "PGUSER=bot_gateway").line
	var listening struct{ Address string }
	if err := json.Unmarshal([]byte(line), &listening); err != nil {
		t.Fatal(err)
	}
	s.gateway = "http://" + listening.Address
	s.publish(t)
	s.recorder = s.start(t, "worker", "Started Worker", "WORKER_TASK_QUEUE="+runrecord.TaskQueue)
	s.startWorkers(t)
	s.setVersion(t)
	s.start(t, "dispatcher", "run 시작", "DATABASE_URL="+testenv.As(t, s.db, "bot_dispatcher"))
	return s
}

// publish는 게시기를 띄운다. 요청만 가짜 GitHub로 보낸다.
func (s *stack) publish(t *testing.T) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	db := testenv.As(t, s.db, "bot_publisher")
	defs, defsErr := dispatch.OpenDefinitions(s.bots, s.settings)
	store, storeErr := inbox.Open(t.Context(), db)
	once, onceErr := publish.OpenOnce(t.Context(), db)
	blocks, blocksErr := dispatch.OpenBlocks(t.Context(), db, log)
	if err := errors.Join(defsErr, storeErr, onceErr, blocksErr); err != nil {
		t.Fatal(err)
	}
	p := &publish.Publisher{Index: defs.Index(), Inbox: store, Once: once, Allow: blocks.CheckApproval,
		GitHub: publish.NewGitHub(func() (string, error) { return "test-token", nil }, &http.Client{Transport: s.world})}
	w := worker.New(s.temporal, publish.TaskQueue, worker.Options{DisableWorkflowWorker: true})
	p.Register(w)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		w.Stop()
		store.Close()
		once.Close()
		blocks.Close()
	})
}

// startWorkers는 봇의 큐를 받는 워크플로 워커와 활동 워커를 띄운다.
func (s *stack) startWorkers(t *testing.T) {
	t.Helper()
	s.workflows = s.start(t, "worker", "Started Worker", "PGUSER=bot_worker", "WORKER_MODE=workflow", "WORKER_TASK_QUEUE="+queue)
	s.startActivities(t)
}

func (s *stack) startActivities(t *testing.T) {
	t.Helper()
	s.activities = s.start(t, os.Args[0], "Started Worker", "DATABASE_URL="+testenv.As(t, s.db, "bot_worker"), modelURL+"="+s.world.url)
}

// kill은 SIGKILL을 보내고 끝날 때까지 기다린다.
func (p *process) kill(t *testing.T) {
	t.Helper()
	p.killed = true
	if err := p.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-p.exited
}

type process struct {
	*exec.Cmd
	line   string // 시작을 알린 로그
	killed bool
	exited chan struct{}
	stop   func() // 정상 종료를 시키고 확인한다
}

// start는 프로그램을 띄우고 started가 든 로그를 기다린다. 테스트가 끝나면 stop을 부른다.
func (s *stack) start(t *testing.T, name, started string, env ...string) *process {
	t.Helper()
	var args []string
	if name == "dispatcher" {
		args = []string{"run", "-bots", s.bots, "-settings", s.settings}
	}
	path := name
	if !filepath.IsAbs(name) {
		path = filepath.Join(s.bin, name)
	}
	p := &process{Cmd: exec.Command(path, args...), exited: make(chan struct{})}
	p.Env = append(slices.Clone(s.env), env...)
	output, err := p.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	p.Stdout = p.Stderr // Temporal SDK의 기본 로거는 표준 출력에 쓴다
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	lines := make(chan string, 1)
	go func() {
		defer close(p.exited)
		for scan := bufio.NewScanner(output); scan.Scan(); {
			_, _ = fmt.Fprintln(t.Output(), time.Now().Format(time.TimeOnly), filepath.Base(name)+":", scan.Text())
			if strings.Contains(scan.Text(), started) {
				select {
				case lines <- scan.Text():
				default:
				}
			}
		}
	}()
	p.stop = sync.OnceFunc(func() {
		_ = p.Process.Signal(syscall.SIGTERM) // 이미 끝났으면 오류다
		<-p.exited
		if err := p.Wait(); err != nil && !p.killed {
			t.Errorf("%s: %v", name, err)
		}
	})
	t.Cleanup(p.stop)
	select {
	case p.line = <-lines:
	case <-p.exited:
		t.Fatalf("%s가 시작하지 않음", name)
	case <-time.After(time.Minute):
		t.Fatalf("%s가 1분 안에 시작하지 않음", name)
	}
	return p
}

// setVersion은 워크플로와 활동 워커가 모두 폴링할 때까지 기다리고 그 버전을 큐의 현재 버전으로 정한다.
func (s *stack) setVersion(t *testing.T) {
	t.Helper()
	for _, kind := range []enums.TaskQueueType{enums.TASK_QUEUE_TYPE_WORKFLOW, enums.TASK_QUEUE_TYPE_ACTIVITY} {
		waitFor(t, kind.String()+" 폴러", func() (bool, string) {
			d, err := s.temporal.DescribeTaskQueue(t.Context(), queue, kind)
			if err != nil {
				return false, err.Error()
			}
			return slices.ContainsFunc(d.GetPollers(), func(p *taskqueue.PollerInfo) bool {
				return p.GetDeploymentOptions().GetBuildId() == buildID
			}), fmt.Sprint(d.GetPollers())
		})
	}
	waitFor(t, "큐의 현재 버전", func() (bool, string) {
		_, err := s.temporal.WorkerDeploymentClient().GetHandle(queue).SetCurrentVersion(t.Context(), client.WorkerDeploymentSetCurrentVersionOptions{BuildID: buildID})
		return err == nil, fmt.Sprint(err)
	})
}

// deliver는 PR을 연 웹훅을 관문에 보내고 받았다는 응답을 확인한다.
func (s *stack) deliver(t *testing.T, pr int, want string) {
	t.Helper()
	if status, reply := s.send(t, pr); status != http.StatusAccepted || reply != want {
		t.Fatalf("%d번의 관문 응답 %d %q. 기대값 202 %s", pr, status, reply, want)
	}
}

// refuse는 같은 웹훅에 관문이 받지 못했다고 답하는지 확인한다. 출처는 이 답을 보고 다시 보낸다.
func (s *stack) refuse(t *testing.T, pr int) {
	t.Helper()
	if status, reply := s.send(t, pr); status != http.StatusServiceUnavailable {
		t.Fatalf("%d번의 관문 응답 %d %q. 기대값 503", pr, status, reply)
	}
}

func (s *stack) send(t *testing.T, pr int) (status int, reply string) {
	t.Helper()
	body := fmt.Sprintf(`{"action":"opened","sender":{"login":"outside-user","type":"User"},
"repository":{"full_name":%q,"owner":{"login":"example-org"}},"pull_request":{"number":%d,"user":{"type":"User"}}}`, repository, pr)
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.gateway+"/webhooks/github", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-GitHub-Event", "pull_request")
	r.Header.Set("X-GitHub-Delivery", fmt.Sprintf("d-%d", pr))
	r.Header.Set("X-Hub-Signature-256", gateway.Sign([]byte("hook-secret"), []byte(body)))
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close() //nolint:errcheck // 읽기 전용
	text, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, strings.TrimSpace(string(text))
}

func (s *stack) health(t *testing.T) error {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := s.temporal.CheckHealth(ctx, nil)
	return err
}

// runs는 네임스페이스의 작업 실행을 상태마다 센다. 목록은 조금 늦게 바뀐다.
func (s *stack) runs(t *testing.T) map[string]int64 {
	t.Helper()
	r, err := s.temporal.CountWorkflow(t.Context(), &workflowservice.CountWorkflowExecutionsRequest{
		Query: fmt.Sprintf("WorkflowType = %q GROUP BY ExecutionStatus", dispatch.WorkflowType)})
	if err != nil {
		return map[string]int64{err.Error(): 1}
	}
	found := map[string]int64{}
	for _, g := range r.GetGroups() {
		var status string
		if err := converter.GetDefaultDataConverter().FromPayload(g.GetGroupValues()[0], &status); err != nil {
			t.Fatal(err)
		}
		found[status] = g.GetCount()
	}
	return found
}

func (s *stack) number(t *testing.T, query string) (n int) {
	t.Helper()
	if err := s.conn.QueryRow(t.Context(), query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (s *stack) await(t *testing.T, what, query string) {
	t.Helper()
	waitFor(t, what, func() (done bool, _ string) {
		if err := s.conn.QueryRow(t.Context(), query).Scan(&done); err != nil {
			t.Fatal(err)
		}
		return done, ""
	})
}

func waitFor(t *testing.T, what string, done func() (ok bool, now string)) {
	t.Helper()
	for end := time.Now().Add(patience); ; time.Sleep(200 * time.Millisecond) {
		ok, now := done()
		if ok {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%s 안에 되지 않음: %s. 지금 %s", patience, what, now)
		}
	}
}
