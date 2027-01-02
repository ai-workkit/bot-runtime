// worker는 Temporal 작업 큐 하나에서 실행을 받는 공용 워커다. WORKER_MODE=workflow면 task.v1 워크플로를, 아니면 활동을 받는다.
// 받는 활동은 큐가 정한다.
// 설정은 환경 변수로 받는다(README.md 「워커」).
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	_ "time/tzdata" // 시간대 DB가 없는 이미지에서도 정의의 timezone을 확인한다

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/claim"
	"github.com/ai-workkit/bot-runtime/codec"
	"github.com/ai-workkit/bot-runtime/internal/sdkmetrics"
	"github.com/ai-workkit/bot-runtime/model"
	"github.com/ai-workkit/bot-runtime/netout"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/worker/agent"
	"github.com/ai-workkit/bot-runtime/worker/declarative"
	botworkflow "github.com/ai-workkit/bot-runtime/workflow"
)

// 선언형 정의가 있는 큐만 읽는 환경 변수. 앞의 둘은 비밀값 파일의 경로다. DB 비밀번호와 budgetFile은 에이전트와 워크플로 워커도 읽는다.
const (
	modelKeyFile         = "WORKER_ANTHROPIC_KEY_FILE"
	databasePasswordFile = "WORKER_DATABASE_PASSWORD_FILE"
	toolProxy            = "WORKER_TOOL_PROXY"
)

// metricsAddress는 지표를 낼 주소를 바꾸는 환경 변수다.
const metricsAddress = "WORKER_METRICS_ADDRESS"

// buildID는 워커 이미지를 만든 커밋을 담은 환경 변수다. 배포가 넣는다(docs/design/tasks/rt-queues.md 「배포 중 실행 보호」).
const buildID = "WORKER_BUILD_ID"

func main() {
	if err := run(context.Background(), os.Getenv, worker.InterruptCh()); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "worker:", err)
		os.Exit(1)
	}
}

// run은 interrupt를 받을 때까지 작업을 받는다. 워크플로 워커는 활동 워커와 다른 프로세스다. 활동 워커는 agent 큐면 에이전트 워커, record 큐면 기록 워커, 아니면 처리기와 선언형을 함께 받는 워커다.
// 한 프로세스에서 여럿을 띄우지 않는다. 샌드박스 호스트가 처리기를, 처리기 호스트가 런처를 떠안게 된다.
func run(ctx context.Context, getenv func(string) string, interrupt <-chan any) error {
	workflows := getenv(mode) == workflowMode
	if !workflows && getenv(mode) != "" {
		return fmt.Errorf("%s는 비우거나 %s여야 함: %q", mode, workflowMode, getenv(mode))
	}
	names := []string{"TEMPORAL_ADDRESS", "TEMPORAL_NAMESPACE", "WORKER_TASK_QUEUE", "BOTS_DIR", codec.KeyringFileEnv}
	switch queue := getenv("WORKER_TASK_QUEUE"); {
	case workflows:
		names = append(names, buildID, databasePasswordFile, budgetFile)
	case queue == runrecord.TaskQueue: // 정의에서 나오지 않는 큐라 버전을 고정하지 않는다
		names = append(names, tracesEndpoint)
	case queue == agent.TaskQueue:
		names = append(names, tracesEndpoint, buildID)
	default:
		names = append(names, buildID)
	}
	values, err := require(getenv, names...)
	if err != nil {
		return err
	}
	var settings workflowSettings
	if workflows {
		if settings, err = readWorkflowSettings(getenv, values[2], values[3]); err != nil {
			return err
		}
	}
	payloads, err := codec.Load(values[4])
	if err != nil {
		return err
	}
	metrics, stopMetrics, err := sdkmetrics.Serve(cmp.Or(getenv(metricsAddress), sdkmetrics.DefaultAddress))
	if err != nil {
		return fmt.Errorf("%s: %w", metricsAddress, err)
	}
	defer stopMetrics()
	c, err := payloads.Dial(ctx, getenv, client.Options{HostPort: values[0], Namespace: values[1], MetricsHandler: metrics})
	if err != nil {
		return err
	}
	defer c.Close()
	if workflows {
		return runWorkflowWorker(ctx, c, settings, interrupt)
	}
	if values[2] == runrecord.TaskQueue {
		w, err := newRecordWorker(ctx, c, getenv, values[3])
		if err != nil {
			return err
		}
		return w.Run(interrupt)
	}
	bodies, err := bodyReader(getenv, payloads)
	if err != nil {
		return err
	}
	if values[2] == agent.TaskQueue {
		return runAgentWorker(ctx, c, getenv, bodies, interrupt)
	}
	w, err := newHandlerWorker(c, values[2], values[3], getenv(buildID), bodies)
	if err != nil {
		return err
	}
	stop, err := registerDeclarative(ctx, c, w, getenv, values[2], values[3], bodies)
	if err != nil {
		return err
	}
	defer stop()
	return w.Run(interrupt)
}

// registerDeclarative는 queue에 켜진 선언형 정의가 있을 때만 활동을 등록한다.
// 없으면 아무것도 읽지 않아 처리기만 있는 큐의 워커는 모델 키 없이 뜬다. stop은 작업이 모두 끝난 뒤에 부른다.
func registerDeclarative(ctx context.Context, c client.Client, w worker.ActivityRegistry, getenv func(string) string, queue, botsDir string, bodies task.Bodies) (stop func(), err error) {
	defs, err := declarative.Definitions(botsDir, queue)
	if err != nil || len(defs) == 0 {
		return func() {}, err
	}
	paths, err := require(getenv, modelKeyFile, databasePasswordFile, budgetFile)
	if err != nil {
		return nil, err
	}
	key, keyErr := readSecret(paths[0])
	password, passwordErr := readSecret(paths[1])
	prices, pricesErr := budget.ReadConfig(paths[2])
	if err := errors.Join(keyErr, passwordErr, pricesErr); err != nil {
		return nil, err
	}
	external, err := netout.New(model.AnthropicURL)
	if err != nil {
		return nil, err
	}
	queries, release, err := storedQueries(getenv, c)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	dsn := databaseURL(password)
	slots, err := budget.OpenSlots(ctx, dsn, declarative.Limits(botsDir))
	if err != nil {
		return nil, err
	}
	daily, err := budget.OpenDaily(ctx, dsn, prices, botworkflow.Definitions{Dir: botsDir}.Budget)
	if err != nil {
		slots.Close()
		return nil, err
	}
	stop = func() {
		daily.Close()
		slots.Close()
		release()
	}
	runner, err := declarative.New(declarative.Config{
		BotsDir:   botsDir,
		Queue:     queue,
		Models:    map[string]model.Client{model.AnthropicProvider: model.NewAnthropic(key, external)},
		ToolProxy: getenv(toolProxy),
		Slots:     slots,
		Daily:     daily,
		Queries:   queries,
		Bodies:    bodies,
		Resend:    declarative.ResendWaits,
	})
	if err != nil {
		daily.Close()
		slots.Close()
		return nil, err
	}
	runner.Register(w)
	return stop, nil
}

// bodyReader는 128KiB를 넘는 이벤트 본문을 읽는다. 저장소 설정이 없으면 nil이고 그런 작업은 실패한다.
func bodyReader(getenv func(string) string, payloads *codec.Codec) (task.Bodies, error) {
	bucket, err := claim.ReadBucket(getenv)
	if err != nil || bucket == nil {
		return nil, err
	}
	return claim.NewReader(payloads, *bucket), nil
}

// databaseURL의 나머지 접속 정보는 pgx가 PGHOST 같은 libpq 환경 변수에서 읽는다.
func databaseURL(password string) string { return "postgres://?password=" + url.QueryEscape(password) }

// readSecret은 파일의 비밀값을 읽는다. 앞뒤 공백은 뺀다.
func readSecret(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", fmt.Errorf("%s 파일이 비어 있음", path)
	}
	return value, nil
}

// require는 필수 환경 변수를 names 순서로 읽고, 빠진 이름을 한 번에 알린다.
func require(getenv func(string) string, names ...string) ([]string, error) {
	values := make([]string, len(names))
	var missing []error
	for i, name := range names {
		if values[i] = getenv(name); values[i] == "" {
			missing = append(missing, fmt.Errorf("환경 변수 %s가 없음", name))
		}
	}
	return values, errors.Join(missing...)
}
