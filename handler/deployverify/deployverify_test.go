package deployverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/deploy-check/ghapi"
	"github.com/ai-workkit/deploy-check/job"
	"github.com/ai-workkit/deploy-check/run"
	"github.com/ai-workkit/deploy-check/targets"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

const (
	repository = "example-org/example-repo"
	demo       = "apps/demo/kustomization.yaml"
	orders     = "apps/orders/kustomization.yaml"
)

var before, after = strings.Repeat("a", 40), strings.Repeat("b", 40)

// files는 설정 저장소다. before의 버전은 v1, after는 v2다.
type files struct{ err error }

func (f files) ReadFile(_ context.Context, repo, path, sha string) ([]byte, error) {
	service, ok := map[string]string{demo: "demo", orders: "orders"}[path]
	if repo != repository || !ok {
		return nil, ghapi.ErrNotFound
	}
	tag := map[string]string{before: "v1", after: "v2"}[sha]
	return fmt.Appendf(nil, "images:\n- {name: ghcr.io/example/%s, newTag: %s}\n", service, tag), f.err
}

// jobs는 서비스마다 정한 판정을 내는 가짜 실행기다. 판정이 없는 서비스는 ctx가 끝날 때까지 끝나지 않는다.
type jobs struct {
	verdicts map[string]run.Verdict
	cleanup  string
	configs  []job.Config
	started  func()
}

func (j *jobs) Run(ctx context.Context, c job.Config) (run.Result, error) {
	j.configs = append(j.configs, c)
	if j.started != nil {
		j.started()
	}
	now := time.Now().UTC()
	r := run.Result{SchemaVersion: 1, RunID: c.RunID, Service: c.Service, Target: c.Target, TargetVersion: c.TargetVersion,
		StartedAt: now, FinishedAt: now, Verdict: j.verdicts[c.Service], CleanupError: j.cleanup}
	if r.Verdict == "" {
		<-ctx.Done()
		r.Verdict, r.Reason = run.Undecidable, run.Cancelled
		return r, nil
	}
	r.VersionChecked, r.ExpectedSource, r.SuiteDigest = true, "rule", "sha256:"+strings.Repeat("c", 64)
	if r.Verdict == run.Fail {
		r.Files = []run.FileResult{{Name: "items.hurl", Verdict: run.Fail, Failures: []run.Failure{{Message: "응답에서 온 글"}}}}
	}
	return r, nil
}

func newHandler(t *testing.T, j *jobs) *Handler {
	t.Helper()
	rules, err := targets.Load("testdata/rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	h, err := New(Config{Rules: rules, Files: files{}, Jobs: j, Image: "deploy-check:ci", Namespace: "deploy-check"})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func push(t *testing.T, repo string, changed ...string) task.Task {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"repository": map[string]string{"full_name": repo}, "ref": "refs/heads/main", "before": before, "after": after,
		"created": false, "deleted": false, "forced": false, "sender": map[string]string{"login": "octocat"},
		"commits": []any{map[string]any{"modified": changed}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e, err := event.New(event.Received{Source: event.SourceGitHub, Tenant: "example-org", Type: "push", DedupeKey: "delivery-1", Body: payload}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	v, err := task.FromEvent(task.Run{
		Bot: &botdef.Definition{ID: "deploy-verify", DataScope: "internal", Output: botdef.Output{Publish: "none"},
			Budget: botdef.Budget{Timeout: botdef.Duration{Duration: 15 * time.Minute}}},
		Version: "0123456789abcdef", Deadline: time.Now().Add(time.Hour), TraceParent: "00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01",
	}, e, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func handle(ctx context.Context, t *testing.T, h *Handler, v task.Task) (map[string]any, error) {
	t.Helper()
	ctx, notes := runrecord.Begin(ctx)
	out, proposals, err := h.Handle(ctx, v)
	if len(proposals) != 0 || out.Body != "" {
		t.Errorf("출력 %+v, 제안 %v", out, proposals)
	}
	part, partErr := notes.Partial()
	if partErr != nil {
		t.Fatal(partErr)
	}
	var r struct{ Attrs map[string]any }
	if err := json.Unmarshal(part.Run, &r); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(part.Run), "응답에서") {
		t.Errorf("대상의 응답이 기록에 들어감: %s", part.Run)
	}
	return r.Attrs, err
}

// has는 attrs에 want가 모두 같은 값으로 있는지 본다. 값이 nil이면 없어야 한다.
func has(t *testing.T, attrs, want map[string]any) {
	t.Helper()
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if attrs[k] != want[k] {
			t.Errorf("%s = %v, 기대값 %v", k, attrs[k], want[k])
		}
	}
}

func TestHandle_OneService(t *testing.T) {
	for verdict, passed := range map[run.Verdict]float64{run.Pass: 1, run.Fail: 0} {
		t.Run(string(verdict), func(t *testing.T) {
			j := &jobs{verdicts: map[string]run.Verdict{"demo": verdict}}
			v := push(t, repository, demo, "README.md")
			attrs, err := handle(t.Context(), t, newHandler(t, j), v)
			if err != nil {
				t.Fatal(err)
			}
			has(t, attrs, map[string]any{
				"bot.deploy_check.service": "demo", "bot.deploy_check.target_version": "v2", "bot.deploy_check.verdict": string(verdict),
				"bot.deploy_check.results": "demo@v2=" + string(verdict), "bot.deploy_check.passed": passed, "bot.deploy_check.failed": 1 - passed,
				"bot.execution_status": nil, "bot.deploy_check.cleanup": nil,
			})
			if len(j.configs) != 1 || j.configs[0].Target != "http://demo.demo.svc:8080" || j.configs[0].BotVersion != v.BotVersion ||
				j.configs[0].Image != "deploy-check:ci" || j.configs[0].Namespace != "deploy-check" {
				t.Errorf("실행 %+v", j.configs)
			}
		})
	}
}

func TestHandle_ManyServices(t *testing.T) {
	j := &jobs{verdicts: map[string]run.Verdict{"demo": run.Pass, "orders": run.Fail}, cleanup: "job 삭제 실패"}
	attrs, err := handle(t.Context(), t, newHandler(t, j), push(t, repository, demo, orders))
	if err != nil {
		t.Fatal(err)
	}
	has(t, attrs, map[string]any{
		"bot.deploy_check.results": "demo@v2=pass,orders@v2=fail", "bot.deploy_check.passed": 1.0, "bot.deploy_check.failed": 1.0,
		"bot.deploy_check.service": nil, "bot.deploy_check.cleanup": "failed", "bot.execution_status": nil,
	})
}

// 상한보다 먼저 멈춰, 끝난 서비스의 판정과 끝나지 않은 서비스가 함께 남는다.
func TestHandle_TimeoutKeepsResults(t *testing.T) {
	h := newHandler(t, &jobs{verdicts: map[string]run.Verdict{"demo": run.Pass}})
	h.wrapUp = 20 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), h.wrapUp+300*time.Millisecond)
	defer cancel()
	attrs, err := handle(ctx, t, h, push(t, repository, demo, orders))
	if err != nil || ctx.Err() != nil {
		t.Fatalf("오류 %v, 상한 %v", err, ctx.Err())
	}
	has(t, attrs, map[string]any{
		"bot.deploy_check.results": "demo@v2=pass,orders@v2=undecidable:cancelled", "bot.execution_status": "undecidable",
		"bot.deploy_check.passed": 1.0, "bot.deploy_check.undecidable": 1.0,
	})
}

// 워커가 멈추면 판정 불가로 끝내지 않고 다시 시도하게 둔다. 다시 시도한 실행은 같은 Job 이름을 쓴다.
func TestHandle_CancelIsRetried(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	j := &jobs{started: cancel}
	h, v := newHandler(t, j), push(t, repository, demo)
	if attrs, err := handle(ctx, t, h, v); !errors.Is(err, context.Canceled) || len(attrs) != 0 {
		t.Fatalf("속성 %v, 오류 %v", attrs, err)
	}
	j.verdicts = map[string]run.Verdict{"demo": run.Pass}
	if _, err := handle(t.Context(), t, h, v); err != nil {
		t.Fatal(err)
	}
	if len(j.configs) != 2 || j.configs[0].RunID != j.configs[1].RunID {
		t.Errorf("실행 %+v", j.configs)
	}
}

func TestHandle_Ignored(t *testing.T) {
	for name, c := range map[string]struct {
		task task.Task
		want string
	}{
		"규칙에 없는 저장소": {push(t, "example-org/other", demo), "repository_not_allowed"},
		"다른 파일":      {push(t, repository, "README.md"), "no_matching_file"},
	} {
		t.Run(name, func(t *testing.T) {
			j := &jobs{}
			attrs, err := handle(t.Context(), t, newHandler(t, j), c.task)
			if err != nil || len(j.configs) != 0 {
				t.Fatalf("실행 %v, 오류 %v", j.configs, err)
			}
			has(t, attrs, map[string]any{"bot.deploy_check.ignored": c.want, "bot.deploy_check.passed": 0.0, "bot.execution_status": nil})
		})
	}
}

func TestHandle_Rejects(t *testing.T) {
	issue, scheduled, customer := push(t, repository, demo), push(t, repository, demo), push(t, repository, demo)
	issue.EventRef.Type = "issues.opened"
	scheduled.Input = nil
	customer.DataScope = "customer"
	broken := push(t, repository, demo)
	broken.Input.Body = []byte(`{"ref":"refs/heads/main"}`)
	for name, v := range map[string]task.Task{"다른 이벤트": issue, "이벤트 없음": scheduled, "고객 데이터": customer, "빠진 필드": broken} {
		j := &jobs{verdicts: map[string]run.Verdict{"demo": run.Pass}}
		if attrs, err := handle(t.Context(), t, newHandler(t, j), v); err == nil || len(attrs) != 0 || len(j.configs) != 0 {
			t.Errorf("%s: 속성 %v, 실행 %v, 오류 %v", name, attrs, j.configs, err)
		}
	}
	// 결과를 기록으로 바꾸지 못하면 성공으로 끝내지 않는다.
	if _, err := handle(t.Context(), t, newHandler(t, &jobs{verdicts: map[string]run.Verdict{"demo": "unknown"}}), push(t, repository, demo)); err == nil {
		t.Error("모르는 판정을 받아들임")
	}
	h := newHandler(t, &jobs{verdicts: map[string]run.Verdict{"demo": run.Pass}})
	h.check.Files = files{errors.New("503")}
	if _, err := handle(t.Context(), t, h, push(t, repository, demo)); err == nil {
		t.Error("설정 저장소를 읽지 못했는데 성공함")
	}
}

func TestNew_Rejects(t *testing.T) {
	rules, err := targets.Load("testdata/rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	full := Config{Rules: rules, Files: files{}, Jobs: &jobs{}, Image: "deploy-check:ci", Namespace: "deploy-check"}
	for name, change := range map[string]func(*Config){
		"규칙":     func(c *Config) { c.Rules = targets.Rules{} },
		"저장소 읽기": func(c *Config) { c.Files = nil },
		"Job 실행": func(c *Config) { c.Jobs = nil },
		"이미지":    func(c *Config) { c.Image = "" },
		"네임스페이스": func(c *Config) { c.Namespace = "" },
	} {
		c := full
		change(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s 없이 만들어짐", name)
		}
	}
}
