package runrecord

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-record/otelrecord"
	"github.com/ai-workkit/bot-record/record"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/task"
)

// TaskQueue는 기록을 내보내는 워커만 받는 작업 큐다. 어느 큐의 실행이든 기록은 여기로 보낸다.
const TaskQueue = "record"

// ErrType은 기록을 남기지 못해 실패한 실행의 ApplicationError 종류다.
const ErrType = "run_record"

// bot-record의 스키마에 없는 속성 이름.
const (
	ErrorType    = "bot.error_type"     // 실패한 실행이나 단계의 ApplicationError 종류
	EventTraceID = "bot.event_trace_id" // 실행을 부른 관문 span의 trace
	ExternalRef  = "bot.external_ref"   // 승인된 액션이 바깥 시스템에 만든 결과의 id. bot-guard의 실행 기록과 같은 이름
	PublishedRef = "bot.published_ref"  // 실행의 출력을 게시해 생긴 글의 id
)

const activityName = "runrecord.write"

// 측정값이 아닌 설계 값이다.
const (
	writeTimeout = 2 * otelrecord.DefaultEmitTimeout // 한 번의 시도
	// writeDeadline은 기록 워커나 Collector가 멈췄을 때 실행을 붙들어 두는 시간이다. 지나면 실행이 실패한다.
	writeDeadline = time.Hour
)

// Execute는 워크플로에서 run을 부르고 실행 하나의 기록을 남긴다. 실패하거나 취소된 실행도 남긴다.
// run은 활동의 결과에 든 record.Run(없으면 nil)을 돌려준다. 실패할 때 돌려준 값은 오류 details의 기록과 합친다. 기록을 남기지 못하면 run이 성공했어도 오류다.
func Execute(ctx workflow.Context, t task.Task, run func(workflow.Context) (jsontext.Value, error)) error {
	part, runErr := run(ctx)
	if workflow.IsContinueAsNewError(runErr) {
		return runErr // 이어서 도는 실행이 끝날 때 남긴다
	}
	var r record.Run
	var err error
	if runErr != nil { // 앞 활동의 기록과 실패한 활동이 오류에 담은 기록을 함께 남긴다
		part, err = Merge(part, PartOf(runErr))
	}
	if err == nil {
		// 시작 시각은 Temporal의 실행 목록과 같은 값이라야 대사의 하루 경계가 맞는다.
		r, err = build(t, workflow.GetInfo(ctx).WorkflowStartTime, workflow.Now(ctx), part, runErr)
	}
	if err == nil {
		err = write(ctx, r)
	}
	switch {
	case err == nil:
		return runErr
	case runErr == nil:
		return temporal.NewNonRetryableApplicationError("실행 기록을 남기지 못함", ErrType, err)
	default:
		return temporal.NewNonRetryableApplicationError(fmt.Sprintf("실행이 실패했고 기록도 남기지 못함: %v", err), ErrType, runErr)
	}
}

func write(ctx workflow.Context, r record.Run) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	ctx, cancel := workflow.NewDisconnectedContext(ctx) // 취소된 실행도 기록한다
	defer cancel()
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		TaskQueue:              TaskQueue,
		StartToCloseTimeout:    writeTimeout,
		ScheduleToCloseTimeout: writeDeadline,
		RetryPolicy:            &temporal.RetryPolicy{MaximumInterval: time.Minute},
	})
	return workflow.ExecuteActivity(ctx, activityName, Partial{Run: data}).Get(ctx, nil)
}

// PartOf는 실패한 활동이 오류 details에 넣은 기록을 찾는다. 없으면 nil이다.
func PartOf(err error) jsontext.Value {
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || !app.HasDetails() {
		return nil
	}
	var details [2]json.RawMessage // 선언형은 첫 값이 사용량이나 넘은 상한이고 처리기는 첫 값이 기록이다
	if app.Details(&details[0], &details[1]) != nil {
		return nil // 이 형식이 아닌 오류
	}
	for _, data := range details {
		var p Partial
		if json.Unmarshal(data, &p) == nil && len(p.Run) > 0 {
			return p.Run
		}
	}
	return nil
}

// build는 작업에서 나오는 속성과 실행의 결과를 활동이 남긴 part에 더한다.
func build(t task.Task, start, end time.Time, part jsontext.Value, runErr error) (record.Run, error) {
	r := record.Run{}
	if len(part) > 0 {
		var err error
		if r, err = record.DecodeRun(bytes.NewReader(part)); err != nil {
			return record.Run{}, err
		}
	}
	event, err := otelrecord.ContextWithTraceParent(context.Background(), t.TraceParent)
	if err != nil {
		return record.Run{}, err
	}
	fixed := record.Span{
		record.BotID: t.BotID, record.BotVersion: t.BotVersion, record.Trigger: t.Trigger, record.TaskKey: t.TaskID,
		record.DataScope: t.DataScope, record.EventID: t.EventRef.DedupeKey, record.ActorChain: t.ActorChain(),
	}
	if parent := trace.SpanContextFromContext(event); parent.IsValid() {
		fixed[EventTraceID] = parent.TraceID().String()
	}
	if t.OnBehalfOf != "" {
		fixed[record.OnBehalfOf] = t.OnBehalfOf
	}
	defaults := record.Span{record.ExecutionStatus: "success", record.LatencyMs: end.Sub(start).Milliseconds()}
	if to := t.ReplyTo; to != nil {
		for key, value := range map[string]string{record.ChannelID: to.Channel, record.ThreadID: to.ThreadTS, record.Repository: to.Repository} {
			if value != "" {
				defaults[key] = value
			}
		}
		if strings.HasPrefix(t.EventRef.Type, "pull_request") { // 다른 이벤트의 번호는 이슈일 수 있다
			defaults[record.PRNumber] = to.Number
		}
	}
	if r.Attrs == nil {
		r.Attrs = record.Span{}
	}
	for key, value := range fixed {
		if got, ok := r.Attrs[key]; ok && got != value { // 다른 봇이나 다른 요청자의 실행으로 남는 것을 막는다
			return record.Run{}, fmt.Errorf("runrecord: 활동이 남긴 %s가 작업과 다름", key)
		}
		r.Attrs[key] = value
	}
	for key, value := range defaults {
		if _, ok := r.Attrs[key]; !ok {
			r.Attrs[key] = value
		}
	}
	if runErr != nil {
		r.Attrs[record.ExecutionStatus], r.Attrs[ErrorType] = Outcome(runErr)
	}
	r.Start, r.End = start, end
	for i := range r.Steps { // 워커와 Temporal 서버의 시계 차이로 실행 밖에 놓인 단계를 안으로 옮긴다
		s := &r.Steps[i]
		s.Start, s.End = clamp(s.Start, start, end), clamp(s.End, start, end)
	}
	return r, nil
}

func clamp(at, start, end time.Time) time.Time {
	switch {
	case at.Before(start):
		return start
	case at.After(end):
		return end
	}
	return at
}

// Outcome은 실패한 실행의 bot.execution_status와 오류 종류다. 시간 초과인 종류는 모두 _timeout으로 끝난다.
func Outcome(err error) (status, kind string) {
	var app *temporal.ApplicationError
	var timeout *temporal.TimeoutError
	switch {
	case errors.As(err, &app):
		if strings.HasSuffix(app.Type(), "_timeout") {
			return "timeout", app.Type()
		}
		return "failure", app.Type()
	case errors.As(err, &timeout):
		return "timeout", "temporal_timeout"
	case temporal.IsCanceledError(err):
		return "failure", "canceled"
	}
	return "failure", "unknown"
}

// Recorder는 기록을 검사하고 OTLP로 내보내는 활동이다.
type Recorder struct {
	tracer   trace.Tracer
	open     Open         // 있으면 tracer 대신 쓰고, 수신기가 받은 것을 확인한다
	failed   atomic.Int64 // SDK가 뒤에서 보내다 실패한 횟수
	internal []string     // runtime.yaml의 internal_providers. 여기 없는 모델 제공자는 외부로 본다
}

// Open은 otelrecord.NewProvider로 내보낼 곳을 연다.
type Open func(context.Context) (*sdktrace.TracerProvider, error)

// NewConfirmed는 수신기가 기록을 모두 받은 뒤에만 활동을 성공으로 끝내는 Recorder를 만든다.
// 받지 못하면 활동이 실패해 다시 시도하고, 다시 보낸 기록은 trace와 span의 id가 같다.
// OTel의 전역 오류 처리기를 바꾸므로 프로세스에 하나만 둔다.
func NewConfirmed(ctx context.Context, botsDir string, open Open) (*Recorder, error) {
	r, err := New(botsDir, nil)
	if err != nil {
		return nil, err
	}
	provider, err := open(ctx) // 설정이 틀리면 작업을 받기 전에 멈춘다
	if err != nil {
		return nil, err
	}
	r.open = open
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		r.failed.Add(1)
		slog.Warn("실행 기록을 보내지 못함", "err", err)
	}))
	return r, provider.Shutdown(ctx)
}

// New는 botsDir의 runtime.yaml을 읽는다. 이 Recorder는 tracer에 span을 넘기면 끝나고, 나갔는지는 보지 않는다.
func New(botsDir string, tracer trace.Tracer) (*Recorder, error) {
	config, err := botdef.ReadRuntime(botsDir)
	if err != nil {
		return nil, err
	}
	return &Recorder{tracer: tracer, internal: config.InternalProviders}, nil
}

// Register는 활동을 TaskQueue의 워커에 등록한다.
func (r *Recorder) Register(w worker.ActivityRegistry) {
	w.RegisterActivityWithOptions(r.write, activity.RegisterOptions{Name: activityName})
}

// write는 부모 없는 span으로 남긴다. 관문 span 아래에 붙이면 trace 이름이 관문의 것이라 봇별로 셀 수 없다.
func (r *Recorder) write(ctx context.Context, p Partial) error {
	run, err := record.DecodeRun(bytes.NewReader(p.Run))
	external := r.external(run)
	if err == nil {
		err = run.Validate(external)
	}
	if err != nil {
		reason := err.Error() // 위반한 값의 일부가 들어 있을 수 있다
		if run.Attrs[record.DataScope] != "internal" {
			reason = "data_scope가 internal이 아니라 내용을 남기지 않음"
		}
		return temporal.NewNonRetryableApplicationError("실행 기록이 bot-record의 검사에 걸림: "+reason, ErrType, nil)
	}
	if r.open != nil {
		return r.confirm(ctx, run, external)
	}
	_, err = otelrecord.Emit(context.Background(), r.tracer, run, otelrecord.Options{ExternalProviders: external})
	return err
}

// confirm은 보낼 곳을 시도마다 새로 연다. 함께 쓰면 다른 활동의 ForceFlush가 이 기록까지 보내다 실패해도 여기서는 알 수 없다.
func (r *Recorder) confirm(ctx context.Context, run record.Run, external []string) error {
	provider, err := r.open(ctx)
	if err != nil {
		return err
	}
	// 실패한 뒤에는 대기열을 비우느라 오래 걸릴 수 있어 기다리지 않는다. 성공했으면 남은 span이 없다.
	defer func() { go func() { _ = provider.Shutdown(context.WithoutCancel(ctx)) }() }()
	failed := r.failed.Load()
	tracer := provider.Tracer("github.com/ai-workkit/bot-runtime/runrecord")
	if _, err := otelrecord.Emit(context.Background(), tracer, run, otelrecord.Options{ExternalProviders: external, StableIDs: true}); err != nil {
		return err
	}
	// 기한이 지나면 대기열에 span이 남았는데도 ForceFlush가 nil을 돌려줄 수 있어 ctx도 본다.
	if err := errors.Join(provider.ForceFlush(ctx), ctx.Err()); err != nil {
		return fmt.Errorf("수신기가 실행 기록을 받지 않음: %w", err)
	}
	// ForceFlush는 그 앞에 나간 배치의 실패를 돌려주지 않는다. 다른 활동의 실패도 세지만 다시 보내도 trace는 하나다.
	if r.failed.Load() != failed {
		return errors.New("실행 기록의 일부를 수신기가 받지 않음")
	}
	return nil
}

func (r *Recorder) external(run record.Run) []string {
	spans := []record.Span{run.Attrs}
	for _, s := range run.Steps {
		spans = append(spans, s.Attrs)
	}
	var names []string
	for _, attrs := range spans {
		if name, ok := attrs[record.ProviderName].(string); ok && !slices.Contains(r.internal, name) {
			names = append(names, name)
		}
	}
	return names
}
