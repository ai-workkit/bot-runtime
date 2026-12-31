//go:build integration

package workflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/ai-workkit/bot-approval/reqauth"
	"github.com/ai-workkit/bot-approval/signature"
	"github.com/ai-workkit/bot-record/record"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/gateway/slack/approvalgate"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/inbox"
	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/internal/testenv"
	"github.com/ai-workkit/bot-runtime/propose"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/publish/document"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
)

const botQueue = "domain-platform-team"

// behavior는 이벤트의 중복 키로 처리기의 동작을 고른다.
type behavior struct{ started chan string }

func (b behavior) Handle(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
	runrecord.Set(ctx, map[string]any{"bot.example.files": 3})
	switch key := t.EventRef.DedupeKey; {
	case strings.HasPrefix(key, "panic"):
		panic("버그")
	case strings.HasPrefix(key, "block"):
		b.started <- key
		<-ctx.Done()
		return task.Output{}, nil, ctx.Err()
	}
	out, err := t.NewOutput(task.Result{Body: "바뀐 파일 3개"})
	if strings.HasPrefix(t.EventRef.DedupeKey, "review") {
		return out, []handler.ProposedAction{{
			Action: "post_review_comment", Params: map[string]any{}, Reason: "이유", EvidenceRefs: []string{},
			Attachments: []handler.Attachment{{Name: "comments.json", Content: []byte("[]")}},
		}}, err
	}
	if strings.HasPrefix(t.EventRef.DedupeKey, "propose") {
		return out, []handler.ProposedAction{{Action: "create_issue", Params: map[string]any{}, Reason: "이유", EvidenceRefs: []string{}}}, err
	}
	return out, nil, err
}

// github는 댓글을 받는 가짜 GitHub이다. hold가 있으면 닫힐 때까지 응답을 미룬다.
type fakeGitHub struct {
	mu       sync.Mutex
	comments []string
	hold     chan struct{}
	held     chan struct{}
	reviews  []review
}

// review는 GitHub에 올린 리뷰다.
type review struct {
	CommitID string `json:"commit_id"`
	Body     string `json:"body"`
}

const reviewsPath = "/repos/example-org/example-repo/pulls/7/reviews"

// review는 리뷰를 올리고 다시 읽는 요청에 답한다.
func (g *fakeGitHub) review(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case r.Method == http.MethodPost:
		var posted review
		if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		g.reviews = append(g.reviews, posted)
		_, _ = io.WriteString(w, `{"id":901}`)
	case strings.HasSuffix(r.URL.Path, "/comments"):
		_, _ = io.WriteString(w, `[]`)
	default:
		last := g.reviews[len(g.reviews)-1]
		_ = json.NewEncoder(w).Encode(map[string]string{"state": "COMMENTED", "commit_id": last.CommitID, "body": last.Body})
	}
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, reviewsPath) {
		g.review(w, r)
		return
	}
	var body struct {
		Body string `json:"body"`
	}
	data, err := io.ReadAll(r.Body)
	if err != nil || r.Method != http.MethodPost || r.URL.Path != "/repos/example-org/example-repo/issues/7/comments" || json.Unmarshal(data, &body) != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	g.mu.Lock()
	hold, held := g.hold, g.held
	g.mu.Unlock()
	if hold != nil {
		held <- struct{}{}
		<-hold
	}
	g.mu.Lock()
	g.comments = append(g.comments, body.Body)
	g.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
	_, _ = io.WriteString(w, `{"id":900}`)
}

func (g *fakeGitHub) posted() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.comments...)
}

// fakeOntology는 제안 p-1의 상태를 답한다. answers를 차례로 주고 마지막은 되풀이한다.
type fakeOntology struct {
	mu      sync.Mutex
	answers []string
	asked   int

	executed int // 게시기가 남긴 실행 결과의 수
}

func (o *fakeOntology) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/v1/proposals/p-1/executions" {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.executed++
		return
	}
	if r.Method != http.MethodGet || r.URL.Path != "/v1/proposals/p-1/status" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	answer := o.answers[min(o.asked, len(o.answers)-1)]
	o.asked++
	_, _ = io.WriteString(w, `{"proposal_id":"p-1",`+answer+`}`)
}

func (o *fakeOntology) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.asked
}

// toServer는 운영 코드의 주소를 바꾸지 않고 요청을 가짜 서버로 보낸다.
type toServer struct{ url *url.URL }

func (s toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = s.url.Scheme, s.url.Host, ""
	return http.DefaultTransport.RoundTrip(r)
}

// system은 inbox부터 게시까지를 실제 서버와 DB로 띄운 것이다. 모두 이 프로세스에서 돈다.
type system struct {
	bot      string
	db       string
	temporal client.Client
	inbox    *inbox.Store
	github   *fakeGitHub
	ontology *fakeOntology
	blocks   *dispatch.Blocks
	envelope []byte // 승인 게이트가 내주는 문서

	gateAsked atomic.Int64
	records   *tracetest.InMemoryExporter
	handler   behavior
}

func newSystem(t *testing.T, dailyRuns string) *system {
	t.Helper()
	return newSystemOf(t, "pr-size", dailyRuns, "[]")
}

// newSystemOf는 예제 처리기의 정의를 이름과 액션만 바꿔 쓴다.
func newSystemOf(t *testing.T, bot, dailyRuns, actions string) *system {
	t.Helper()
	s := &system{bot: bot, db: testenv.Postgres(t, "../migrations"), github: new(fakeGitHub), records: tracetest.NewInMemoryExporter(),
		handler: behavior{started: make(chan string, 10)}}
	bots := t.TempDir()
	if err := os.CopyFS(bots, os.DirFS("../handler/example/bots")); err != nil {
		t.Fatal(err)
	}
	def := filepath.Join(bots, "pr-size", "bot.yaml")
	text, err := os.ReadFile(def)
	if err != nil || !bytes.Contains(text, []byte("max_runs_per_day: 200")) {
		t.Fatal("pr-size의 하루 실행 수", err)
	}
	text = bytes.Replace(text, []byte("max_runs_per_day: 200"), []byte("max_runs_per_day: "+dailyRuns), 1)
	text = bytes.Replace(text, []byte("actions: []"), []byte("actions: "+actions), 1)
	text = bytes.Replace(text, []byte("id: pr-size"), []byte("id: "+bot), 1)
	if err := os.WriteFile(def, text, 0o600); err != nil {
		t.Fatal(err)
	}
	if bot != "pr-size" {
		if err := os.Rename(filepath.Join(bots, "pr-size"), filepath.Join(bots, bot)); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	settings, config := filepath.Join(dir, "settings.json"), filepath.Join(dir, "budget.yaml")
	for path, text := range map[string]string{
		settings: `{"values": {"pr_size_repositories": ["example-org/example-repo"]}}`,
		config:   "max_steps_per_run: 10\nspike: {days: 7, multiplier: 3, min_tokens: 1000}\n",
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 이력 파일에 호스트명이 남지 않게 identity를 정한다
	options := testenv.TemporalOptions(t)
	options.Identity = "itest"
	if s.temporal, err = client.DialContext(t.Context(), options); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.temporal.Close)
	ctx := context.WithoutCancel(t.Context())
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	if s.inbox, err = inbox.Open(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.inbox.Close)

	slots, err := budget.OpenSlots(ctx, s.db, func(string) (budget.Limits, error) { return budget.Limits{Bot: 4, Total: 4}, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(slots.Close)
	budgetConfig, err := budget.ReadConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	daily, err := budget.OpenDaily(ctx, s.db, budgetConfig, func(botID string) (botdef.Budget, error) {
		defs, _, err := botdef.Lint(bots)
		if err != nil {
			return botdef.Budget{}, err
		}
		for _, d := range defs {
			if d.ID == botID {
				return d.Budget, nil
			}
		}
		return botdef.Budget{}, temporal.NewNonRetryableApplicationError("정의에 없는 봇", ErrTypeDefinition, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(daily.Close)

	defs, err := dispatch.OpenDefinitions(bots, settings)
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := dispatch.OpenBlocks(ctx, s.db, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(blocks.Close)
	s.blocks = blocks
	once, err := publish.OpenOnce(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(once.Close)
	server := httptest.NewServer(s.github)
	t.Cleanup(server.Close)
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	publisher := &publish.Publisher{
		Index: defs.Index(), Inbox: s.inbox, Once: once, Allow: blocks.CheckApproval, Blocked: blocks.StartBlocked,
		GitHub: publish.NewGitHub(func() (string, error) { return "test-token", nil }, &http.Client{Transport: toServer{address}}),
	}

	recorder, err := runrecord.New(bots, trace.NewTracerProvider(trace.WithSyncer(s.records)).Tracer(""))
	if err != nil {
		t.Fatal(err)
	}
	runner, err := handler.New(bots, map[string]handler.Handler{"pr-size": s.handler})
	if err != nil {
		t.Fatal(err)
	}

	s.ontology = &fakeOntology{answers: []string{`"status":"pending","expires_at":1`, `"status":"approved","expires_at":1`,
		`"status":"executed","expires_at":1,"execution":{"result":"succeeded"}`}}
	decided := httptest.NewServer(s.ontology)
	t.Cleanup(decided.Close)
	key, err := reqauth.ParseKey(strings.Repeat("0b", 32))
	if err != nil {
		t.Fatal(err)
	}
	publisher.Decisions, err = publish.NewDecisions(signedhttp.Config{URL: decided.URL, Key: key})
	if err != nil {
		t.Fatal(err)
	}

	start := func(queue string, o worker.Options, register func(worker.Worker)) {
		w := worker.New(s.temporal, queue, o)
		register(w)
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Stop)
	}
	start(botQueue, worker.Options{LocalActivityWorkerOnly: true}, func(w worker.Worker) {
		Definitions{Dir: bots}.Register(w)
		slots.Register(w)
		daily.Register(w)
	})
	start(botQueue, worker.Options{DisableWorkflowWorker: true}, func(w worker.Worker) { runner.Register(w) })
	start(runrecord.TaskQueue, worker.Options{DisableWorkflowWorker: true}, func(w worker.Worker) { recorder.Register(w) })
	start(publish.TaskQueue, worker.Options{DisableWorkflowWorker: true}, func(w worker.Worker) { publisher.Register(w) })

	if publisher.Executions, err = publish.NewExecutions(signedhttp.Config{URL: decided.URL, Key: key}, "itest"); err != nil {
		t.Fatal(err)
	}
	s.connectGate(t, publisher, key)
	// 온톨로지가 바로 승인한 제안이다. 카드가 없어 게시기의 승인 방이 필요하지 않다
	start(schedule.TaskQueue, worker.Options{DisableWorkflowWorker: true}, func(w worker.Worker) {
		w.RegisterActivityWithOptions(func(context.Context, handler.ProposedAction) (propose.Receipt, error) {
			return propose.Receipt{ProposalID: "p-1", Status: propose.StatusApproved, ExpiresAt: time.Now().Add(time.Hour).UTC()}, nil
		}, activity.RegisterOptions{Name: propose.Activity})
	})

	dispatching, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- (&dispatch.Dispatcher{
			Index: defs.Index, Queue: func(string) (string, error) { return botQueue, nil },
			Inbox: s.inbox, Temporal: s.temporal, Blocked: func(context.Context, string) bool { return false }, Log: log,
		}).Run(dispatching)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return s
}

// put은 관문이 PR 이벤트를 저장한 것처럼 inbox에 넣고 그 작업의 id를 돌려준다.
func (s *system) put(t *testing.T, key string) string {
	t.Helper()
	got, err := s.inbox.Put(t.Context(), prOpened(key))
	if err != nil || got != inbox.Stored {
		t.Fatalf("Put = %q, %v", got, err)
	}
	return s.bot + ":github:" + key
}

func prOpened(key string) event.Received {
	return event.Received{Source: event.SourceGitHub, Tenant: "example-org", Type: "pull_request.opened", DedupeKey: key,
		Body: []byte(`{"action":"opened","sender":{"login":"outside-user","type":"User"},
"repository":{"full_name":"example-org/example-repo","owner":{"login":"example-org"}},
"pull_request":{"number":7,"changed_files":3,"additions":120,"deletions":4,"user":{"type":"User"}}}`)}
}

// wait는 디스패처가 시작한 실행이 끝날 때까지 기다리고 그 결과를 돌려준다.
func (s *system) wait(t *testing.T, id string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for {
		err := s.temporal.GetWorkflow(ctx, id, "").Get(ctx, nil)
		var notFound *serviceerror.NotFound
		if !errors.As(err, &notFound) || ctx.Err() != nil {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// roots는 id의 실행 기록이다.
func (s *system) roots(id string) []map[string]any {
	var found []map[string]any
	for _, span := range s.records.GetSpans() {
		if got := values(span.Attributes); !span.Parent.IsValid() && got["bot.task_key"] == id {
			found = append(found, got)
		}
	}
	return found
}

// record는 id의 실행 기록 하나다.
func (s *system) record(t *testing.T, id string) map[string]any {
	t.Helper()
	found := s.roots(id)
	if len(found) != 1 {
		t.Fatalf("%s의 실행 기록 %d건, 기대값 1", id, len(found))
	}
	return found[0]
}

func (s *system) cancel(t *testing.T, id string) {
	t.Helper()
	if err := s.temporal.CancelWorkflow(t.Context(), id, ""); err != nil {
		t.Fatal(err)
	}
}

func receive[T any](t *testing.T, ch chan T, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Minute):
		t.Fatal("1분 안에 오지 않음: " + what)
	}
}

// succeed, failRun, cancelRun, cancelWhilePublishing은 결과마다 실행 하나를 만들고 끝을 확인한다.
func (s *system) succeed(t *testing.T) string {
	t.Helper()
	before := len(s.github.posted())
	id := s.put(t, "ok-1")
	if err := s.wait(t, id); err != nil {
		t.Fatal(err)
	}
	if posted := s.github.posted(); len(posted) != before+1 || posted[before] != "바뀐 파일 3개" {
		t.Errorf("게시한 글 %q", posted)
	}
	got := s.record(t, id)
	if got["bot.execution_status"] != "success" || got[runrecord.PublishedRef] != "900" || got["bot.example.files"] != int64(3) {
		t.Errorf("기록 %v", got)
	}
	return id
}

func (s *system) failRun(t *testing.T) string {
	t.Helper()
	before := len(s.github.posted())
	id := s.put(t, "panic-1")
	var app *temporal.ApplicationError
	if err := s.wait(t, id); !errors.As(err, &app) || app.Type() != handler.ErrTypePanic {
		t.Errorf("오류 %v", err)
	}
	if got := s.record(t, id); got[runrecord.ErrorType] != handler.ErrTypePanic || got["bot.example.files"] != int64(3) {
		t.Errorf("기록 %v", got)
	}
	if n := len(s.github.posted()); n != before {
		t.Errorf("실패한 실행이 게시함")
	}
	return id
}

func (s *system) propose(t *testing.T) string {
	t.Helper()
	id := s.put(t, "propose-1")
	if err := s.wait(t, id); err != nil {
		t.Fatal(err)
	}
	if got := s.record(t, id); got[record.ProposalID] != "p-1" || got[record.ApprovalStatus] != "approved" || got[runrecord.PublishedRef] != "900" {
		t.Errorf("기록 %v", got)
	}
	// 다시 읽는 횟수는 이력에 남지 않는다
	scheduled := 0
	for _, e := range history(t, s.temporal, id).Events {
		if e.GetActivityTaskScheduledEventAttributes().GetActivityType().GetName() == publish.DecisionActivity {
			scheduled++
		}
	}
	if n := s.ontology.count(); n != 3 || scheduled != 1 {
		t.Errorf("상태를 %d번 읽고 이력에 %d번 남음", n, scheduled)
	}
	return id
}

// 취소는 heartbeat의 응답으로 오므로 10초쯤 걸린다.
func (s *system) cancelRun(t *testing.T) string {
	t.Helper()
	before := len(s.github.posted())
	id := s.put(t, "block-1")
	receive(t, s.handler.started, "처리기 시작")
	s.cancel(t, id)
	if err := s.wait(t, id); !temporal.IsCanceledError(err) {
		t.Errorf("오류 %v, 기대값은 취소", err)
	}
	if got := s.record(t, id); got[runrecord.ErrorType] != "canceled" {
		t.Errorf("기록 %v", got)
	}
	if n := len(s.github.posted()); n != before {
		t.Errorf("취소한 실행이 게시함")
	}
	return id
}

func (s *system) cancelWhilePublishing(t *testing.T) string {
	t.Helper()
	hold, held := make(chan struct{}), make(chan struct{}, 1)
	release := sync.OnceFunc(func() { close(hold) })
	s.github.mu.Lock()
	s.github.hold, s.github.held = hold, held
	s.github.mu.Unlock()
	t.Cleanup(release)
	before := len(s.github.posted())
	id := s.put(t, "ok-held")
	receive(t, held, "게시 요청")
	s.cancel(t, id)
	// 취소를 처리한 워크플로 작업이 끝난 뒤에 게시를 끝낸다
	waitCanceled(t, s.temporal, id)
	release()
	if err := s.wait(t, id); err != nil {
		t.Errorf("올라간 실행의 오류 %v", err)
	}
	s.github.mu.Lock()
	s.github.hold = nil // 뒤의 게시가 held에 막히지 않게 한다
	s.github.mu.Unlock()
	if n := len(s.github.posted()); n != before+1 {
		t.Errorf("게시 %d건, 기대값 %d", n, before+1)
	}
	if got := s.record(t, id); got["bot.execution_status"] != "success" || got[runrecord.PublishedRef] != "900" {
		t.Errorf("기록 %v", got)
	}
	return id
}

// waitCanceled는 취소 요청 뒤의 워크플로 작업이 완료될 때까지 기다린다.
func waitCanceled(t *testing.T, c client.Client, id string) {
	t.Helper()
	for end := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		requested := false
		for _, e := range history(t, c, id).Events {
			switch e.EventType {
			case enums.EVENT_TYPE_WORKFLOW_EXECUTION_CANCEL_REQUESTED:
				requested = true
			case enums.EVENT_TYPE_WORKFLOW_TASK_COMPLETED:
				if requested {
					return
				}
			}
		}
		if time.Now().After(end) {
			t.Fatal("취소를 처리한 워크플로 작업이 없음")
		}
	}
}

func history(t *testing.T, c client.Client, id string) *historypb.History {
	t.Helper()
	var h historypb.History
	for events := c.GetWorkflowHistory(t.Context(), id, "", false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT); events.HasNext(); {
		e, err := events.Next()
		if err != nil {
			t.Fatal(err)
		}
		h.Events = append(h.Events, e)
	}
	return &h
}

func TestTask_EventToPost(t *testing.T) {
	newSystem(t, "200").succeed(t)
}

func TestTask_OneRecordPerOutcome(t *testing.T) {
	s := newSystem(t, "200")
	ids := []string{s.succeed(t), s.failRun(t), s.cancelRun(t)}
	for _, id := range ids {
		s.record(t, id)
	}
}

func TestTask_CancelWhilePublishing(t *testing.T) {
	newSystem(t, "200").cancelWhilePublishing(t)
}

// 실제 서버의 이력 넷을 재생한다. UPDATE_HISTORY=1이면 testdata/history를 다시 쓴다.
func TestTask_RecordsHistory(t *testing.T) {
	s := newSystem(t, "200")
	for name, run := range map[string]func(*testing.T) string{
		histories[0]: s.succeed, histories[1]: s.failRun, histories[2]: s.cancelRun, histories[3]: s.cancelWhilePublishing, histories[4]: s.propose,
	} {
		t.Run(name, func(t *testing.T) {
			id := run(t)
			h := history(t, s.temporal, id)
			replayer := worker.NewWorkflowReplayer()
			replayer.RegisterWorkflowWithOptions(Run, workflow.RegisterOptions{Name: dispatch.WorkflowType})
			if err := replayer.ReplayWorkflowHistoryWithOptions(nil, h, worker.ReplayWorkflowHistoryOptions{OriginalExecution: workflow.Execution{ID: id}}); err != nil {
				t.Fatal(err)
			}
			if os.Getenv("UPDATE_HISTORY") == "1" {
				save(t, filepath.Join(historyDir, name+".json"), h)
			}
		})
	}
}

// save는 고정 큐 이름의 호스트명을 지우고 이력을 쓴다.
func save(t *testing.T, path string, h *historypb.History) {
	t.Helper()
	for _, e := range h.Events {
		if q := e.GetWorkflowTaskScheduledEventAttributes().GetTaskQueue(); q.GetKind() == enums.TASK_QUEUE_KIND_STICKY {
			q.Name = "sticky"
		}
	}
	data, err := protojson.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, data, "", " "); err != nil {
		t.Fatal(err)
	}
	out.WriteByte('\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 결정을 기다리는 실행은 운영자의 취소를 바로, 봇의 차단을 다음에 읽을 때 듣는다.
func TestTask_StopsWaiting(t *testing.T) {
	for kind, stop := range map[string]func(s *system) error{
		"canceled": func(s *system) error {
			_, err := s.blocks.Cancel(t.Context(), s.temporal, "pr-size", "운영자", "멈춤")
			return err
		},
		budget.Blocked: func(s *system) error {
			return s.blocks.Block(t.Context(), "pr-size", dispatch.ScopeStart, "운영자", "멈춤")
		},
	} {
		t.Run(kind, func(t *testing.T) {
			s := newSystem(t, "200")
			s.ontology.answers = []string{`"status":"pending","expires_at":1`}
			id := s.put(t, "propose-stop")
			for end := time.Now().Add(time.Minute); s.ontology.count() == 0; time.Sleep(100 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("상태를 읽지 않음")
				}
			}
			if err := stop(s); err != nil {
				t.Fatal(err)
			}
			if err := s.wait(t, id); err == nil {
				t.Error("성공으로 끝남")
			}
			if got := s.record(t, id); got[runrecord.ErrorType] != kind || got[record.ProposalID] != "p-1" || got[record.ApprovalStatus] != "approved" {
				t.Errorf("기록 %v", got)
			}
		})
	}
}

// connectGate는 승인 게이트, 관문의 승인 문서 채우기, 게시기를 잇는다. DB에는 운영의 역할로 접속한다.
func (s *system) connectGate(t *testing.T, p *publish.Publisher, key reqauth.Key) {
	t.Helper()
	const keyID = "itest"
	defs, err := signature.NewActionDefs(publish.ReviewDefinition)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := signature.New(signature.Config{KeyID: keyID, Seed: bytes.Repeat([]byte{7}, signature.SeedSize), MaxTTL: 30 * time.Minute, Actions: defs})
	if err != nil {
		t.Fatal(err)
	}
	if p.Verifier, err = publish.NewVerifier(map[string]string{keyID: signer.PublicKey()}); err != nil {
		t.Fatal(err)
	}
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if caller, err := reqauth.Verify(map[string][]reqauth.Key{"runtime": {key}}, r, nil, time.Now()); err != nil || caller != "runtime" {
			t.Errorf("승인 게이트의 호출자 %q, %v", caller, err)
		}
		if r.Method != http.MethodGet || r.URL.Path != "/v1/approvals/p-1/envelope" {
			t.Errorf("승인 게이트의 요청 %s %s", r.Method, r.URL.Path)
		}
		s.gateAsked.Add(1)
		_, _ = w.Write(s.envelope)
	}))
	t.Cleanup(gate.Close)
	s.envelope = sign(t, signer, publish.ReviewDefinition)

	requests, err := document.Open(t.Context(), testenv.As(t, s.db, "bot_publisher"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(requests.Close)
	p.Documents = requests
	filling, err := document.Open(t.Context(), testenv.As(t, s.db, "bot_gateway"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(filling.Close)
	documents, err := approvalgate.NewDocuments(approvalgate.Config{URL: gate.URL, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if err := filling.Fill(ctx, documents.Fetch); err != nil && ctx.Err() == nil {
				t.Error(err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
}

const reviewedSHA = "0123456789abcdef0123456789abcdef01234567"

// sign은 제안 p-1의 리뷰를 정책으로 승인한 문서다.
func sign(t *testing.T, signer *signature.Signer, def signature.ActionDef) []byte {
	t.Helper()
	sum := sha256.Sum256([]byte("[]"))
	doc := signature.Payload{
		ProposalID: "p-1", Action: def.Action, ActionTypeVersion: def.Version, Target: "pr:example-org/example-repo#7", BoundSHA: reviewedSHA,
		Reason: "이유", Approvers: []string{signature.PolicyApprover(def.Action, def.Version)}, Nonce: strings.Repeat("ab", 16),
		Params: signature.Params{
			signature.StringParam("pr", "pr:example-org/example-repo#7"), signature.StringParam("head_sha", reviewedSHA),
			signature.StringParam("comments", "comments.json"), signature.StringParam("summary", "리뷰 요약"),
		},
		Attachments:  []signature.Attachment{{Name: "comments.json", SHA256: hex.EncodeToString(sum[:]), Size: 2}},
		CardTemplate: signature.CardTemplate, ApprovedAt: time.Now().Unix(), ExpiresAt: time.Now().Add(20 * time.Minute).Unix(),
	}
	card, err := signature.NewCard(def, signature.CardInput{
		Target: doc.Target, BoundSHA: doc.BoundSHA, Reason: doc.Reason, Params: doc.Params, Attachments: doc.Attachments,
	})
	if err != nil {
		t.Fatal(err)
	}
	if doc.CardSHA256, err = card.SHA256(); err != nil {
		t.Fatal(err)
	}
	out, err := signer.Sign(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// 정책으로 승인된 리뷰가 관문을 거쳐 온 승인 문서로 PR에 한 번 올라가고, 그 id가 기록과 온톨로지에 남는다.
// 승인 문서는 워크플로 이력에 나타나지 않는다.
func TestTask_PostsApprovedReview(t *testing.T) {
	s := newSystemOf(t, "review-bot", "200", "[post_review_comment]")
	s.ontology.answers = []string{`"status":"approved","expires_at":1`}
	id := s.put(t, "review-1")
	if err := s.wait(t, id); err != nil {
		t.Fatal(err)
	}
	s.github.mu.Lock()
	defer s.github.mu.Unlock()
	if len(s.github.reviews) != 1 || s.github.reviews[0] != (review{reviewedSHA, "리뷰 요약"}) || s.ontology.executed != 1 || s.gateAsked.Load() != 1 {
		t.Errorf("리뷰 %+v, 남긴 실행 %d개, 문서 읽기 %d번", s.github.reviews, s.ontology.executed, s.gateAsked.Load())
	}
	got := s.record(t, id)
	if got[record.ExecutionStatus] != "success" || got[runrecord.ExternalRef] != "901" || got[record.ProposalID] != "p-1" || got[record.ApprovalStatus] != "approved" {
		t.Errorf("기록 %v", got)
	}
	data, err := protojson.Marshal(history(t, s.temporal, id))
	if err != nil {
		t.Fatal(err)
	}
	var e struct{ Sig string }
	if err := json.Unmarshal(s.envelope, &e); err != nil || e.Sig == "" {
		t.Fatal("승인 문서의 서명을 읽지 못함", err)
	}
	for _, payload := range regexp.MustCompile(`"data":"([^"]+)"`).FindAllSubmatch(data, -1) {
		plain, err := base64.StdEncoding.DecodeString(string(payload[1]))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(plain, []byte(e.Sig)) || bytes.Contains(plain, []byte(base64.StdEncoding.EncodeToString(s.envelope))) {
			t.Error("워크플로 이력에 승인 문서가 있음")
		}
	}
}

func TestTask_DuplicateEventPostsOnce(t *testing.T) {
	s := newSystem(t, "200")
	id := s.put(t, "ok-dup")
	if got, err := s.inbox.Put(t.Context(), prOpened("ok-dup")); err != nil || got == inbox.Stored {
		t.Fatalf("두 번째 Put = %q, %v", got, err)
	}
	if err := s.wait(t, id); err != nil {
		t.Fatal(err)
	}

	conn, err := pgx.Connect(t.Context(), s.db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(t.Context())) }()
	exec := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	// 커서를 되돌려 디스패처가 같은 자리를 다시 읽게 한다
	exec("ALTER TABLE inbox_cursor DISABLE TRIGGER inbox_cursor_forward")
	exec("UPDATE inbox_cursor SET last_id = 0 WHERE consumer = 'dispatcher'")
	exec("ALTER TABLE inbox_cursor ENABLE TRIGGER inbox_cursor_forward")
	// 뒤에 넣은 이벤트가 끝나면 디스패처가 앞의 것도 다시 지난 것이다
	if err := s.wait(t, s.put(t, "ok-after")); err != nil {
		t.Fatal(err)
	}
	if posted := s.github.posted(); len(posted) != 2 {
		t.Errorf("게시 %d건, 기대값 2(이벤트마다 하나)", len(posted))
	}
	s.record(t, id)
}

func TestTask_DailyLimit(t *testing.T) {
	s := newSystem(t, "1")
	s.succeed(t)
	id := s.put(t, "ok-2")
	var app *temporal.ApplicationError
	if err := s.wait(t, id); !errors.As(err, &app) || app.Type() != budget.Exceeded {
		t.Errorf("오류 %v, 기대값 %s", err, budget.Exceeded)
	}
	if got := s.record(t, id); got[runrecord.ErrorType] != budget.Exceeded {
		t.Errorf("기록 %v", got)
	}
	if n := len(s.github.posted()); n != 1 {
		t.Errorf("게시 %d건, 기대값 1", n)
	}
}
