package workflow

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/ai-workkit/bot-record/record"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/propose"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/worker/agent"
	"github.com/ai-workkit/bot-runtime/worker/declarative"
)

const definitionTail = `owner: platform-team
tier: domain
triggers: [{source: schedule, name: daily, cron: "0 9 * * *", timezone: UTC, missed_run: skip}]
models: []
tools: []
actions: []
output: {publish: none}
data_scope: internal
budget: {max_concurrency: 2, max_runs_per_day: 1, max_tokens_per_run: 0, timeout: 1m, max_cost_per_day: 0}
`

// kinds는 kind마다 정의 하나가 있는 디렉터리를 만든다. 봇 id는 <kind>-bot이다.
func kinds(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("../examples/bots")); err != nil {
		t.Fatal(err)
	}
	// GitHub Actions에서 도는 외부 봇은 트리거를 둘 수 없다
	noTrigger := strings.Replace(definitionTail, `[{source: schedule, name: daily, cron: "0 9 * * *", timezone: UTC, missed_run: skip}]`, "[]", 1)
	for id, text := range map[string]string{
		"browser-bot": "kind: external\nexternal: {runs_on: temporal}\n" + definitionTail,
		"actions-bot": "kind: external\nexternal: {runs_on: github_actions, workflow: example-org/example-repo/.github/workflows/run.yml}\n" + noTrigger,
	} {
		if err := os.Mkdir(filepath.Join(dir, id), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, id, "bot.yaml"), []byte("id: "+id+"\nenabled: true\n"+text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// job은 botID의 이벤트 작업이다. 게시 대상이 있다.
func job(botID string) task.Task {
	now := time.Now().UTC().Truncate(time.Second)
	return task.Task{
		TaskID: botID + ":github:d-1", BotID: botID, BotVersion: "0123456789abcdef", Trigger: task.TriggerInterject, DataScope: "internal",
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		EventRef:    task.EventRef{Source: "github", Tenant: "example-org", Type: "pull_request.opened", DedupeKey: "d-1", ReceivedAt: now, InboxID: 1},
		Input:       &task.Input{BodyRole: "data", BodyOrigin: "github_webhook", Body: jsontext.Value("{}")},
		Deadline:    now.Add(10 * time.Minute),
		Budget:      task.Budget{TimeoutSeconds: 60},
		ReplyTo:     &task.Target{Kind: "github", Repository: "example-org/example-repo", Number: 7},
	}
}

func scheduled(botID string) task.Task {
	t := job(botID)
	at := t.EventRef.ReceivedAt
	t.TaskID = botID + ":schedule:daily:" + at.Format(time.RFC3339)
	t.Trigger = task.TriggerSchedule
	t.EventRef = task.EventRef{Source: "schedule", Type: "daily", DedupeKey: "daily:" + at.Format(time.RFC3339), ReceivedAt: at}
	t.ReplyTo, t.Input = nil, nil
	return t
}

func output(t *testing.T, j task.Task, body string) task.Output {
	t.Helper()
	out, err := j.NewOutput(task.Result{Body: body})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func part(attrs record.Span) runrecord.Partial { return runrecord.Partial{Run: runrecord.Attrs(attrs)} }

type externalResult struct {
	Output task.Output    `json:"output"`
	Run    jsontext.Value `json:"run"`
}

// invoked는 부른 활동 하나다.
type invoked struct {
	name, queue string
	bound       time.Duration // ScheduleToCloseTimeout
}

// harness는 가짜 활동을 등록한 테스트 환경이다. 기록 활동만 실제 것이다.
type harness struct {
	env      *testsuite.TestWorkflowEnvironment
	exporter *tracetest.InMemoryExporter
	mu       sync.Mutex // 결정을 기다리는 활동은 함께 돈다
	calls    []invoked
	posted   []task.Output
	cards    []publish.ApprovalCard
	job      *handler.AgentJob // 처리기가 에이전트에 맡길 일
	real     *handler.Runner   // 있으면 가짜 대신 부른다
	spent    runrecord.Partial // agent.run이 돌려줄 기록. 활동은 단계만 남긴다
	// 아래를 바꿔 활동의 결과를 정한다. 비어 있으면 성공한다.
	bot      func(j task.Task) (task.Output, runrecord.Partial, []handler.ProposedAction, error)
	publish  func(ctx context.Context) (publish.Receipt, error)
	start    func() error
	slot     func() error
	schedule func() (task.Task, error)
	propose  func(p handler.ProposedAction) (propose.Receipt, error)
	card     func() error
	review   func(a publish.Approved) (publish.Receipt, error)
	decide   func(ctx context.Context, w publish.Waiting) (publish.Decision, error)
}

func newHarness(t *testing.T, j task.Task) *harness {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	h := &harness{env: suite.NewTestWorkflowEnvironment(), exporter: tracetest.NewInMemoryExporter()}
	h.env.SetTestTimeout(time.Minute)
	h.env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: j.TaskID, TaskQueue: "domain-platform-team"})
	h.bot = func(j task.Task) (task.Output, runrecord.Partial, []handler.ProposedAction, error) {
		return output(t, j, "답"), part(record.Span{"bot.example.files": 3}), nil, nil
	}
	h.publish = func(context.Context) (publish.Receipt, error) { return publish.Receipt{Ref: "900"}, nil }
	h.start = func() error { return nil }
	h.slot = func() error { return nil }
	h.schedule = func() (task.Task, error) { return j, nil }
	h.propose = func(p handler.ProposedAction) (propose.Receipt, error) { return pending(j, p, "p-1"), nil }
	h.card = func() error { return nil }
	h.decide = func(context.Context, publish.Waiting) (publish.Decision, error) {
		return publish.Decision{Status: propose.StatusExecuted, Executed: true}, nil
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte("max_total_concurrency: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recorder, err := runrecord.New(dir, sdktrace.NewTracerProvider(sdktrace.WithSyncer(h.exporter)).Tracer(""))
	if err != nil {
		t.Fatal(err)
	}
	recorder.Register(h.env)
	Definitions{Dir: kinds(t)}.Register(registry{h.env})

	note := func(ctx context.Context) {
		info := activity.GetInfo(ctx)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.calls = append(h.calls, invoked{info.ActivityType.Name, info.TaskQueue, info.ScheduleToCloseTimeout})
	}
	register := func(name string, f any) { h.env.RegisterActivityWithOptions(f, activity.RegisterOptions{Name: name}) }
	register(budget.StartActivity, func(context.Context, string, string) error { return h.start() })
	register("budget.acquire_slot", func(context.Context, string, string) (bool, error) { return true, nil })
	register("budget.release_slot", func(context.Context, string) error { return nil })
	register(schedule.Activity, func(context.Context) (task.Task, error) { return h.schedule() })
	register(handler.ActivityName, func(ctx context.Context, j task.Task) (handler.Result, error) {
		note(ctx)
		if h.real != nil {
			return h.real.Run(ctx, j)
		}
		out, p, proposals, err := h.bot(j)
		if h.job != nil && err == nil {
			return handler.Result{Job: h.job, Partial: p}, nil
		}
		return handler.Result{Output: out, Proposals: proposals, Partial: p}, err
	})
	register(declarative.ActivityName, func(ctx context.Context, _ string, j task.Task) (declarative.Result, error) {
		note(ctx)
		out, p, _, err := h.bot(j)
		return declarative.Result{Output: out, Partial: p}, err
	})
	register("agent.run", func(ctx context.Context, j task.Task) (agent.Result, error) {
		note(ctx)
		out, _, _, err := h.bot(j)
		return agent.Result{Output: out, Partial: h.spent}, err
	})
	register(externalActivity, func(ctx context.Context, _ string, j task.Task) (externalResult, error) {
		note(ctx)
		if err := h.slot(); err != nil {
			return externalResult{}, err
		}
		out, p, _, err := h.bot(j)
		return externalResult{out, p.Run}, err
	})
	register(propose.Activity, func(ctx context.Context, p handler.ProposedAction) (propose.Receipt, error) {
		note(ctx)
		return h.propose(p)
	})
	register(publish.CardActivity, func(ctx context.Context, c publish.ApprovalCard) (publish.Receipt, error) {
		note(ctx)
		h.cards = append(h.cards, c)
		return publish.Receipt{Ref: "C0APPROVE/1.0"}, h.card()
	})
	register(publish.DecisionActivity, func(ctx context.Context, w publish.Waiting) (publish.Decision, error) {
		note(ctx)
		return h.decide(ctx, w)
	})
	register(publish.ApprovedActivity, func(ctx context.Context, a publish.Approved) (publish.Receipt, error) {
		note(ctx)
		return h.review(a)
	})
	register(publish.OutputActivity, func(ctx context.Context, _ task.Task, o task.Output) (publish.Receipt, error) {
		note(ctx)
		h.posted = append(h.posted, o)
		return h.publish(ctx)
	})
	return h
}

// registry는 테스트 환경을 Definitions.Register가 받는 모양으로 바꾼다.
type registry struct {
	env *testsuite.TestWorkflowEnvironment
}

func (r registry) RegisterWorkflow(w any)              { r.env.RegisterWorkflow(w) }
func (r registry) RegisterActivity(a any)              { r.env.RegisterActivity(a) }
func (r registry) RegisterNexusService(*nexus.Service) {}
func (r registry) RegisterDynamicActivity(any, activity.DynamicRegisterOptions) {
}
func (r registry) RegisterDynamicWorkflow(any, workflow.DynamicRegisterOptions) {}
func (r registry) RegisterWorkflowWithOptions(w any, o workflow.RegisterOptions) {
	r.env.RegisterWorkflowWithOptions(w, o)
}
func (r registry) RegisterActivityWithOptions(a any, o activity.RegisterOptions) {
	r.env.RegisterActivityWithOptions(a, o)
}

var _ worker.Registry = registry{}

func (h *harness) run(given *task.Task, state State) error {
	h.env.ExecuteWorkflow(Run, given, state)
	return h.env.GetWorkflowError()
}

func (h *harness) names() []string {
	var names []string
	for _, c := range h.calls {
		names = append(names, c.name)
	}
	return names
}

// record는 실행의 루트 span 하나다.
func (h *harness) record(t *testing.T) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, s := range h.exporter.GetSpans() {
		if !s.Parent.IsValid() {
			found = append(found, values(s.Attributes))
		}
	}
	if len(found) != 1 {
		t.Fatalf("실행 기록 %d건, 기대값 1. 워크플로 오류 %v", len(found), h.env.GetWorkflowError())
	}
	return found[0]
}

func values(attrs []attribute.KeyValue) map[string]any {
	m := map[string]any{}
	for _, a := range attrs {
		m[string(a.Key)] = a.Value.AsInterface()
	}
	return m
}

func errType(err error) string {
	if app, ok := errors.AsType[*temporal.ApplicationError](err); ok {
		return app.Type()
	}
	return ""
}

func TestRun_RejectsOtherTask(t *testing.T) {
	event, timer := job("deploy-verify"), scheduled("deploy-verify")
	prefix := "deploy-verify:schedule:daily-2026-12-27T00:00:00Z"
	out := output(t, event, "넣은 글")
	other := job("deploy-verify")
	other.TaskID = "deploy-verify:github:d-2"
	for name, c := range map[string]struct {
		id, continued string
		given         *task.Task
		from          task.Task // schedule.Task의 결과
		state         State
		ok            bool
	}{
		"이벤트":            {id: event.TaskID, given: &event, ok: true},
		"다른 실행의 작업":      {id: other.TaskID, given: &event},
		"예약 흉내를 낸 인자":    {id: prefix, given: &timer},
		"인자 없는 이벤트 작업":   {id: event.TaskID, from: event},
		"예약의 첫 실행":       {id: prefix, from: timer, ok: true},
		"다른 봇의 예약 ID":    {id: "other:schedule:daily-2026-12-27T00:00:00Z", from: timer},
		"다른 예약 이름":       {id: "deploy-verify:schedule:weekly-2026-12-27T00:00:00Z", from: timer},
		"이어진 예약 실행":      {id: prefix, continued: "run-1", given: &timer, ok: true},
		"이어졌지만 ID가 다름":   {id: "x", continued: "run-1", given: &timer},
		"처음 실행에 넘긴 출력":   {id: event.TaskID, given: &event, state: State{Output: &out}},
		"처음 실행에 넘긴 기록":   {id: event.TaskID, given: &event, state: State{Run: runrecord.Attrs(record.Span{"bot.x": 1})}},
		"처음 실행에 넘긴 제안":   {id: event.TaskID, given: &event, state: State{Proposals: []proposal{{}}}},
		"이어진 이벤트 실행의 ID": {id: other.TaskID, continued: "run-1", given: &event},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, event)
			h.env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: c.id})
			h.env.SetContinuedExecutionRunID(c.continued)
			h.schedule = func() (task.Task, error) { return c.from, nil }
			err := h.run(c.given, c.state)
			if c.ok {
				if err != nil || len(h.calls) == 0 {
					t.Fatalf("오류 %v, 활동 %v", err, h.names())
				}
				h.record(t)
				return
			}
			if errType(err) != ErrTypeMismatch || len(h.calls) != 0 || len(h.exporter.GetSpans()) != 0 {
				t.Errorf("오류 %v, 활동 %v, 기록 %d건", err, h.names(), len(h.exporter.GetSpans()))
			}
		})
	}
}

func TestRun_CallsActivityByKind(t *testing.T) {
	for id, want := range map[string]struct{ activity, queue string }{
		"deploy-verify": {handler.ActivityName, "domain-platform-team"},
		"doc-answer":    {declarative.ActivityName, "domain-platform-team"},
		"code-research": {"agent.run", "agent"},
		"browser-bot":   {externalActivity, "domain-platform-team"},
		"actions-bot":   {},
	} {
		t.Run(id, func(t *testing.T) {
			j := job(id)
			h := newHarness(t, j)
			err := h.run(&j, State{})
			got := h.record(t)
			if want.activity == "" {
				if errType(err) != ErrTypeUnsupported || len(h.calls) != 0 || got[runrecord.ErrorType] != ErrTypeUnsupported {
					t.Errorf("오류 %v, 활동 %v, 기록 %v", err, h.names(), got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(h.names(), []string{want.activity, publish.OutputActivity}) {
				t.Fatalf("부른 활동 %v", h.names())
			}
			bot, post := h.calls[0], h.calls[1]
			if bot.queue != want.queue || post.queue != publish.TaskQueue {
				t.Errorf("큐 %q, %q", bot.queue, post.queue)
			}
			// 남은 10분에 정리 시간 2분. 게시는 1시간.
			if bot.bound < 11*time.Minute || bot.bound > 12*time.Minute || post.bound != time.Hour {
				t.Errorf("ScheduleToCloseTimeout %v, %v", bot.bound, post.bound)
			}
			hasSteps := id != "code-research" // 에이전트 활동은 단계만 돌려주고 속성은 남기지 않는다
			if got["bot.execution_status"] != "success" || got[runrecord.PublishedRef] != "900" || (got["bot.example.files"] == int64(3)) != hasSteps {
				t.Errorf("기록 %v", got)
			}
		})
	}
}

// pending은 접수된 제안의 결과다.
func pending(j task.Task, p handler.ProposedAction, id string) propose.Receipt {
	return propose.Receipt{
		ProposalID: id, Status: propose.StatusPending, ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		Card: &publish.ApprovalCard{Task: j, ProposalID: id, ActionType: p.Action, TypeVersion: "6aa4853a8d67f1db", Params: []byte("{}")},
	}
}

// beforeAwait는 결정을 기다리지 않던 코드로 시작한 실행으로 돌린다.
func (h *harness) beforeAwait() {
	h.env.OnGetVersion(awaitProposals, workflow.DefaultVersion, workflow.Version(1)).Return(workflow.DefaultVersion)
}

// proposes는 h의 처리기가 답과 함께 actions를 제안하게 한다.
func (h *harness) proposes(t *testing.T, actions ...string) {
	h.bot = func(j task.Task) (task.Output, runrecord.Partial, []handler.ProposedAction, error) {
		var proposals []handler.ProposedAction
		for _, a := range actions {
			proposals = append(proposals, handler.ProposedAction{Action: a, Reason: "이유"})
		}
		return output(t, j, "답"), part(record.Span{"bot.example.files": 3}), proposals, nil
	}
}

// steps는 제안의 단계다.
func (h *harness) steps() []map[string]any {
	var found []map[string]any
	for _, s := range h.exporter.GetSpans() {
		if s.Parent.IsValid() && s.Name == "proposal" {
			found = append(found, values(s.Attributes))
		}
	}
	return found
}

// 접수된 제안의 카드를 올린 뒤에 답을 게시하고, 결정을 기다린다고 남긴다.
func TestRun_SubmitsProposal(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.beforeAwait()
	h.proposes(t, "create_issue")
	if err := h.run(&j, State{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.names(), []string{handler.ActivityName, propose.Activity, publish.CardActivity, publish.OutputActivity}) {
		t.Fatalf("부른 활동 %v", h.names())
	}
	submit, post := h.calls[1], h.calls[2]
	// 정의의 timeout 1분에 시도 하나의 30초
	if submit.queue != schedule.TaskQueue || submit.bound != 90*time.Second || post.queue != publish.TaskQueue || post.bound != time.Hour {
		t.Errorf("%+v %+v", submit, post)
	}
	if len(h.cards) != 1 || h.cards[0].ProposalID != "p-1" || h.cards[0].Task.TaskID != j.TaskID || h.cards[0].ActionType != "create_issue" {
		t.Errorf("카드 %+v", h.cards)
	}
	got := h.record(t)
	want := map[string]any{
		record.ProposalID: "p-1", record.ApprovalStatus: "pending", record.ActionTypeVersion: "6aa4853a8d67f1db", record.ApprovalExpiresAt: "2027-01-01T00:00:00Z",
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, 기대값 %v", key, got[key], value)
		}
	}
	if got[record.Refusal] != nil || got["bot.example.files"] != int64(3) || got[record.ExecutionStatus] != "success" || got[runrecord.PublishedRef] != "900" {
		t.Errorf("기록 %v", got)
	}
}

// 거부된 제안은 코드를 남기고 실행을 실패로 끝낸다. 접수된 다른 제안의 카드는 올린다.
func TestRun_RefusedProposal(t *testing.T) {
	for refusal, want := range map[string]string{
		"validation:not_duplicate":   "validation:not_duplicate",
		"limit:per_day":              "limit_per_day", // bot-record는 validation 말고는 콜론을 받지 않는다
		"gate:bound_sha_unsupported": "gate_bound_sha_unsupported",
		propose.RefusalAction:        propose.RefusalAction,
	} {
		t.Run(refusal, func(t *testing.T) {
			j := job("deploy-verify")
			h := newHarness(t, j)
			h.proposes(t, "refused")
			h.propose = func(handler.ProposedAction) (propose.Receipt, error) {
				return propose.Receipt{ProposalID: "p-2", Status: propose.StatusRefused, Refusal: refusal}, nil
			}
			err := h.run(&j, State{})
			if errType(err) != ErrTypeRefused || len(h.posted)+len(h.cards) != 0 {
				t.Errorf("오류 %v, 게시 %d건, 카드 %d건", err, len(h.posted), len(h.cards))
			}
			got := h.record(t)
			if got[record.Refusal] != want || got[record.ProposalID] != "p-2" || got[record.ApprovalStatus] != nil ||
				got[record.ExecutionStatus] != "failure" || got[runrecord.ErrorType] != ErrTypeRefused || got["bot.example.files"] != int64(3) {
				t.Errorf("기록 %v", got)
			}
		})
	}
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.beforeAwait()
	h.proposes(t, "refused", "create_issue")
	h.propose = func(p handler.ProposedAction) (propose.Receipt, error) {
		if p.Action == "refused" {
			return propose.Receipt{Status: propose.StatusRefused, Refusal: propose.RefusalAction}, nil
		}
		return pending(j, p, "p-1"), nil
	}
	if err := h.run(&j, State{}); errType(err) != ErrTypeRefused || len(h.posted) != 0 || len(h.cards) != 1 {
		t.Errorf("오류 %v, 게시 %d건, 카드 %d건", err, len(h.posted), len(h.cards))
	}
	steps := h.steps()
	if len(steps) != 2 || steps[0][record.Refusal] != propose.RefusalAction || steps[1][record.ProposalID] != "p-1" || steps[1][record.ApprovalStatus] != "pending" {
		t.Errorf("단계 %v", steps)
	}
	if got := h.record(t); got[record.ProposalID] != nil || got[record.Refusal] != nil { // 어느 제안의 값인지 알 수 없다
		t.Errorf("기록 %v", got)
	}
}

// 다시 보낸 사이에 결정된 제안은 카드가 없다. 승인만 성공이다.
func TestRun_DecidedProposal(t *testing.T) {
	for status, want := range map[string]struct {
		approval any
		ok       bool
	}{
		propose.StatusApproved: {"approved", true},
		propose.StatusExecuted: {"approved", true},
		propose.StatusRejected: {"rejected", false},
		propose.StatusExpired:  {"expired", false},
		propose.StatusFailed:   {nil, false},
	} {
		j := job("deploy-verify")
		h := newHarness(t, j)
		h.beforeAwait()
		h.proposes(t, "create_issue")
		h.propose = func(handler.ProposedAction) (propose.Receipt, error) {
			return propose.Receipt{ProposalID: "p-1", Status: status, ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}, nil
		}
		err := h.run(&j, State{})
		got := h.record(t)
		if (err == nil) != want.ok || !want.ok && errType(err) != ErrTypeNotApproved || got[record.ApprovalStatus] != want.approval ||
			(got[record.ExecutionStatus] == "success") != want.ok || (len(h.posted) == 1) != want.ok || len(h.cards) != 0 {
			t.Errorf("%s: 오류 %v, 기록 %v", status, err, got)
		}
	}
}

// 제안을 낸 뒤에 실패하거나 취소돼도 제안 id가 기록에 남는다.
func TestRun_KeepsProposalAfterFailure(t *testing.T) {
	stop := temporal.NewNonRetryableApplicationError("실패", "stopped", nil)
	for name, c := range map[string]struct {
		set  func(h *harness)
		kind string
		id   any
	}{
		"제출 실패": {func(h *harness) {
			h.propose = func(handler.ProposedAction) (propose.Receipt, error) { return propose.Receipt{}, stop }
		}, "stopped", nil},
		"카드 게시 실패": {func(h *harness) { h.card = func() error { return stop } }, "stopped", "p-1"},
		"카드를 올리는 동안 취소": {func(h *harness) {
			h.card = func() error { h.env.CancelWorkflow(); time.Sleep(50 * time.Millisecond); return nil }
		}, "canceled", "p-1"},
	} {
		t.Run(name, func(t *testing.T) {
			j := job("deploy-verify")
			h := newHarness(t, j)
			h.beforeAwait()
			h.proposes(t, "create_issue")
			c.set(h)
			err := h.run(&j, State{})
			got := h.record(t)
			if err == nil || len(h.posted) != 0 || got[runrecord.ErrorType] != c.kind || got[record.ProposalID] != c.id || got["bot.example.files"] != int64(3) {
				t.Errorf("오류 %v, 게시 %d건, 기록 %v", err, len(h.posted), got)
			}
		})
	}
}

func TestRun_ExternalSlotLost(t *testing.T) {
	j := job("browser-bot")
	h := newHarness(t, j)
	lost := false
	h.slot = func() error {
		if !lost {
			lost = true
			return temporal.NewNonRetryableApplicationError("임대가 끝남", "slot_lost", nil)
		}
		return nil
	}
	if err := h.run(&j, State{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.names(), []string{externalActivity, externalActivity, publish.OutputActivity}) {
		t.Errorf("부른 활동 %v", h.names())
	}
}

func TestRun_RejectsOutput(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.bot = func(j task.Task) (task.Output, runrecord.Partial, []handler.ProposedAction, error) {
		out := output(t, j, "비밀 본문")
		out.TaskID = "deploy-verify:github:d-2"
		return out, part(record.Span{"bot.example.files": 3}), nil, nil
	}
	err := h.run(&j, State{})
	if errType(err) != ErrTypeOutput || strings.Contains(err.Error(), "비밀") || len(h.posted) != 0 {
		t.Errorf("오류 %v, 게시 %d건", err, len(h.posted))
	}
	if got := h.record(t); got["bot.example.files"] != int64(3) || got[runrecord.ErrorType] != ErrTypeOutput {
		t.Errorf("기록 %v", got)
	}
}

func TestRun_NoPostAfterFailure(t *testing.T) {
	t.Run("활동 실패", func(t *testing.T) {
		j := job("deploy-verify")
		h := newHarness(t, j)
		h.bot = func(task.Task) (task.Output, runrecord.Partial, []handler.ProposedAction, error) {
			return task.Output{}, runrecord.Partial{}, nil,
				temporal.NewNonRetryableApplicationError("실패", handler.ErrTypePanic, nil, part(record.Span{"bot.example.files": 3}))
		}
		err := h.run(&j, State{})
		if errType(err) != handler.ErrTypePanic || len(h.posted) != 0 {
			t.Errorf("오류 %v, 게시 %d건", err, len(h.posted))
		}
		if got := h.record(t); got["bot.example.files"] != int64(3) || got[runrecord.ErrorType] != handler.ErrTypePanic {
			t.Errorf("기록 %v", got)
		}
	})
	t.Run("게시 전 취소", func(t *testing.T) {
		j := job("deploy-verify")
		h := newHarness(t, j)
		h.env.OnActivity(handler.ActivityName, mock.Anything, mock.Anything).After(time.Minute).Return(handler.Result{}, nil)
		h.env.RegisterDelayedCallback(h.env.CancelWorkflow, time.Second)
		if err := h.run(&j, State{}); !temporal.IsCanceledError(err) || len(h.posted) != 0 {
			t.Errorf("오류 %v, 게시 %d건", err, len(h.posted))
		}
		if got := h.record(t); got["bot.execution_status"] != "failure" || got[runrecord.ErrorType] != "canceled" {
			t.Errorf("기록 %v", got)
		}
	})
}

func TestRun_KeepsStepsWhenPublishFails(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.publish = func(context.Context) (publish.Receipt, error) {
		return publish.Receipt{}, temporal.NewNonRetryableApplicationError("결과를 모름", publish.ErrTypeUnknown, nil)
	}
	err := h.run(&j, State{})
	if errType(err) != publish.ErrTypeUnknown || len(h.posted) != 1 {
		t.Errorf("오류 %v, 게시 %d번", err, len(h.posted))
	}
	if got := h.record(t); got["bot.example.files"] != int64(3) || got[runrecord.ErrorType] != publish.ErrTypeUnknown || got[runrecord.PublishedRef] != nil {
		t.Errorf("기록 %v", got)
	}
}

// 게시기가 Ref를 비워 돌려주면 속성을 넣지 않는다.
func TestRun_EmptyRef(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.publish = func(context.Context) (publish.Receipt, error) { return publish.Receipt{}, nil }
	if err := h.run(&j, State{}); err != nil {
		t.Fatal(err)
	}
	if got, ok := h.record(t)[runrecord.PublishedRef]; ok {
		t.Errorf("bot.published_ref = %v", got)
	}
}

func TestRun_StopsAtDailyLimit(t *testing.T) {
	for _, kind := range []string{budget.Exceeded, budget.Blocked} {
		j := job("deploy-verify")
		h := newHarness(t, j)
		h.start = func() error { return temporal.NewNonRetryableApplicationError("상한", kind, nil) }
		if err := h.run(&j, State{}); errType(err) != kind || len(h.calls) != 0 {
			t.Errorf("%s: 오류 %v, 활동 %v", kind, err, h.names())
		}
		if got := h.record(t); got[runrecord.ErrorType] != kind {
			t.Errorf("%s: 기록 %v", kind, got)
		}
	}
}

func TestRun_PastDeadline(t *testing.T) {
	// 정의를 찾지 못하는 봇도 deadline이 지났으면 기다리지 않는다
	for _, botID := range []string{"deploy-verify", "unknown-bot"} {
		j := job(botID)
		h := newHarness(t, j)
		h.env.SetStartTime(j.Deadline.Add(time.Second))
		if err := h.run(&j, State{}); errType(err) != ErrTypeTimeout || len(h.calls) != 0 {
			t.Errorf("%s: 오류 %v, 활동 %v", botID, err, h.names())
		}
		if got := h.record(t); got["bot.execution_status"] != "timeout" || got[runrecord.ErrorType] != ErrTypeTimeout {
			t.Errorf("%s: 기록 %v", botID, got)
		}
	}
}

// 하루 실행 수를 세는 동안 deadline이 지나면 활동을 부르지 않는다.
func TestRun_DeadlinePassesBeforeActivity(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.env.OnActivity(budget.StartActivity, mock.Anything, mock.Anything, mock.Anything).After(11 * time.Minute).Return(nil)
	if err := h.run(&j, State{}); errType(err) != ErrTypeTimeout || len(h.calls) != 0 {
		t.Errorf("오류 %v, 활동 %v", err, h.names())
	}
}

// 게시의 기록이 봇의 기록과 어긋나면 성공이라 적지 않는다.
func TestRun_PublishRecordConflict(t *testing.T) {
	j := job("deploy-verify")
	h := newHarness(t, j)
	h.publish = func(context.Context) (publish.Receipt, error) {
		return publish.Receipt{Ref: "900", Partial: part(record.Span{"bot.example.files": 4})}, nil
	}
	if err := h.run(&j, State{}); errType(err) != runrecord.ErrType {
		t.Errorf("오류 %v, 기대값 %s", err, runrecord.ErrType)
	}
}

// 활동 워커가 없으면 서버가 ScheduleToCloseTimeout으로 끝내고 시간 초과로 기록한다. 상한의 값은 TestRun_CallsActivityByKind가 본다.
func TestRun_NoActivityWorker(t *testing.T) {
	j := job("code-research")
	h := newHarness(t, j)
	h.env.OnActivity("agent.run", mock.Anything, mock.Anything).Return(agent.Result{}, temporal.NewTimeoutError(enums.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE, nil))
	err := h.run(&j, State{})
	if _, ok := errors.AsType[*temporal.TimeoutError](err); !ok || len(h.posted) != 0 {
		t.Errorf("오류 %v, 게시 %d건", err, len(h.posted))
	}
	if got := h.record(t); got["bot.execution_status"] != "timeout" || got[runrecord.ErrorType] != "temporal_timeout" {
		t.Errorf("기록 %v", got)
	}
}

func TestRun_MissingDefinition(t *testing.T) {
	j := job("unknown-bot")
	h := newHarness(t, j)
	began := h.env.Now()
	err := h.run(&j, State{})
	if errType(err) != ErrTypeDefinition || len(h.calls) != 0 {
		t.Errorf("오류 %v, 활동 %v", err, h.names())
	}
	if waited := h.env.Now().Sub(began); waited < 4*time.Minute || waited > 6*time.Minute {
		t.Errorf("%v 뒤에 실패함, 기대값은 5분", waited)
	}
	if got := h.record(t); got["bot.execution_status"] != "failure" || got[runrecord.ErrorType] != ErrTypeDefinition {
		t.Errorf("기록 %v", got)
	}
}

func TestRun_NothingToPost(t *testing.T) {
	for name, c := range map[string]struct {
		body   string
		target bool
	}{"대상 없음": {"답", false}, "빈 본문": {"", true}, "공백뿐": {" \n ", true}} {
		t.Run(name, func(t *testing.T) {
			j := job("deploy-verify")
			if !c.target {
				j.ReplyTo = nil
			}
			h := newHarness(t, j)
			h.bot = func(j task.Task) (task.Output, runrecord.Partial, []handler.ProposedAction, error) {
				return output(t, j, c.body), runrecord.Partial{}, nil, nil
			}
			if err := h.run(&j, State{}); err != nil || !slices.Equal(h.names(), []string{handler.ActivityName}) {
				t.Errorf("오류 %v, 활동 %v", err, h.names())
			}
		})
	}
}

// 게시 전에 새 실행으로 넘기고, 이어진 실행은 봇의 활동도 schedule.Task도 다시 부르지 않는다.
func TestRun_ContinuesBeforePublish(t *testing.T) {
	event, timer := job("deploy-verify"), scheduled("deploy-verify")
	timer.ReplyTo = &task.Target{Kind: "slack", App: "notify", Channel: "C0REPORT"}
	for name, c := range map[string]struct {
		id    string
		j     task.Task
		given *task.Task
	}{
		"이벤트": {event.TaskID, event, &event},
		"예약":  {"deploy-verify:schedule:daily-2026-12-27T00:00:00Z", timer, nil},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, c.j)
			h.env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: c.id})
			h.env.SetContinueAsNewSuggested(true)
			err := h.run(c.given, State{})
			var can *workflow.ContinueAsNewError
			if !errors.As(err, &can) || len(h.posted) != 0 || len(h.exporter.GetSpans()) != 0 {
				t.Fatalf("오류 %v, 게시 %d건", err, len(h.posted))
			}
			var next task.Task
			var state State
			if err := converter.GetDefaultDataConverter().FromPayloads(can.Input, &next, &state); err != nil {
				t.Fatal(err)
			}

			h = newHarness(t, c.j)
			h.env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: c.id})
			h.env.SetContinuedExecutionRunID("run-1")
			h.schedule = func() (task.Task, error) { return task.Task{}, errors.New("다시 부르면 안 됨") }
			if err := h.run(&next, state); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(h.names(), []string{publish.OutputActivity}) || h.posted[0].Body != "답" {
				t.Errorf("부른 활동 %v, 게시 %+v", h.names(), h.posted)
			}
			if got := h.record(t); got["bot.example.files"] != int64(3) || got[runrecord.PublishedRef] != "900" {
				t.Errorf("기록 %v", got)
			}
		})
	}
}

const historyDir = "testdata/history"

// historyBeforeAwait는 결정을 기다리지 않던 코드가 남긴 이력이다. 통합 테스트가 다시 쓰지 않는다.
const historyBeforeAwait = "proposed-before-await"

var histories = []string{"success", "activity-failed", "canceled", "canceled-while-publishing", "proposed", historyBeforeAwait}

// 활동을 부르는 순서나 종류를 바꾸면 여기서 실패한다. 이력은 통합 테스트가 다시 쓴다(rt-task-workflow.md 「재생 테스트」).
func TestRun_ReplaysHistory(t *testing.T) {
	for _, name := range histories {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(historyDir, name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			var h historypb.History
			if err := (protojson.UnmarshalOptions{}).Unmarshal(data, &h); err != nil {
				t.Fatal(err)
			}
			replayer := worker.NewWorkflowReplayer()
			replayer.RegisterWorkflowWithOptions(Run, workflow.RegisterOptions{Name: "task.v1"})
			// 재생기는 워크플로 ID를 바꿔 넣으므로 원래 ID를 넘기지 않으면 작업 확인에 걸린다
			id := h.Events[0].GetWorkflowExecutionStartedEventAttributes().GetWorkflowId()
			err = replayer.ReplayWorkflowHistoryWithOptions(nil, &h, worker.ReplayWorkflowHistoryOptions{
				OriginalExecution: workflow.Execution{ID: id},
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
}

func TestRun_HistoryHasNoHost(t *testing.T) {
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	short, _, _ := strings.Cut(host, ".")
	found := 0
	err = filepath.WalkDir(historyDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		found++
		// 고정 큐 이름과 identity는 <pid>@<호스트>@<큐> 모양이다. CI의 호스트명은 만든 곳과 다르므로 모양으로도 본다.
		if strings.Contains(string(data), "@") || strings.Contains(string(data), short) {
			t.Errorf("%s에 호스트명이 있을 수 있음", path)
		}
		return nil
	})
	if err != nil || found != len(histories) {
		t.Errorf("이력 %d개, %v", found, err)
	}
}
