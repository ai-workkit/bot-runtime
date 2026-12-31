// Package deployverify는 deploy-check의 배포 확인을 이 런타임의 처리기로 잇는다. 계약은 docs/design/tasks/rt-deployverify.md.
package deployverify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-workkit/bot-record/record"
	"github.com/ai-workkit/deploy-check/deployverify"
	"github.com/ai-workkit/deploy-check/run"
	deployrecord "github.com/ai-workkit/deploy-check/runrecord"
	"github.com/ai-workkit/deploy-check/targets"
	"go.temporal.io/sdk/activity"

	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

// wrapUp은 확인을 멈춘 뒤 Job을 지우고 결과를 남기는 시간이다. job.Runner의 정리는 요청 세 번에 50초까지 걸린다.
const wrapUp = time.Minute

// Config는 모두 필요하다.
type Config struct {
	Rules     targets.Rules
	Files     deployverify.FileReader // 설정 저장소의 파일
	Jobs      deployverify.JobRunner
	Image     string // deploycheck와 기대값이 든 이미지
	Namespace string // Job을 만들 네임스페이스
}

// Handler는 설정 저장소 push 하나에서 버전이 바뀐 서비스마다 확인 Job을 실행한다. 모델을 부르지 않는다.
type Handler struct {
	check  deployverify.Handler
	wrapUp time.Duration
}

// New는 필수 설정이 있는지 본다. 이미지와 대상의 형식은 작업마다 실행 전에 확인한다.
func New(c Config) (*Handler, error) {
	if len(c.Rules.Repositories) == 0 || c.Files == nil || c.Jobs == nil || c.Image == "" || c.Namespace == "" {
		return nil, errors.New("deployverify: 규칙, 설정 저장소 읽기, Job 실행, 이미지, 네임스페이스가 모두 필요함")
	}
	return &Handler{deployverify.Handler{Rules: c.Rules, Files: c.Files, Jobs: c.Jobs, Image: c.Image, Namespace: c.Namespace}, wrapUp}, nil
}

// body는 관문이 받아 작업에 실은 push 이벤트다. 어댑터는 이벤트 저장소를 따로 읽지 않는다.
type body []byte

func (b body) Load(context.Context, string) ([]byte, error) { return b, nil }

// Handle은 handler.Handler다. 기대값에 실패한 배포도 실행은 성공이고 판정은 기록에 남는다.
func (h *Handler) Handle(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
	if t.EventRef.Source != event.SourceGitHub || t.EventRef.Type != "push" || t.Input == nil {
		return task.Output{}, nil, fmt.Errorf("이 처리기에 없는 트리거: %s %s", t.EventRef.Source, t.EventRef.Type)
	}
	// deployverify는 JSON 작업을 읽을 때만 이것을 본다. 결과에 대상의 응답이 섞여 고객 데이터는 확인하지 않는다.
	if err := deployrecord.CheckCaller(t.BotVersion, t.Trigger, t.DataScope); err != nil {
		return task.Output{}, nil, err
	}
	// 런타임은 상한을 넘긴 실행의 결과를 버린다. 그보다 먼저 멈춰야 끝난 서비스의 판정과 못 한 서비스가 남는다.
	deadline := t.Deadline
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	check := h.check
	check.Events = body(t.Input.Body)
	outcome, err := check.Handle(ctx, deployverify.Task{
		ID: t.TaskID, BotID: t.BotID, BotVersion: t.BotVersion, Trigger: t.Trigger, DataScope: t.DataScope,
		Deadline: deadline.Add(-h.wrapUp), EventRef: t.EventRef.DedupeKey,
	})
	if err != nil {
		return task.Output{}, nil, err
	}
	// 취소는 판정 불가의 결과로 온다. 오류로 바꿔야 다른 워커가 같은 작업을 다시 확인한다.
	if err := ctx.Err(); err != nil {
		return task.Output{}, nil, err
	}
	attrs, err := attributes(ctx, outcome)
	if err != nil {
		return task.Output{}, nil, err
	}
	runrecord.Set(ctx, attrs)
	out, err := t.NewOutput(task.Result{})
	return out, nil, err
}

// attributes는 결과를 실행 기록의 속성으로 바꾼다. 기록은 작업에 하나라, 서비스가 하나일 때만 deploycheck 명령과 같은
// 서비스 속성을 두고 늘 요약을 둔다.
func attributes(ctx context.Context, o deployverify.Outcome) (record.Span, error) {
	attrs := record.Span{}
	verdicts := map[run.Verdict]int{}
	var results, ignored []string
	for _, r := range o.Results {
		own, err := deployrecord.Attributes(r)
		if err != nil {
			return nil, fmt.Errorf("서비스 %s의 결과: %w", r.Service, err)
		}
		if len(o.Results) == 1 {
			attrs = own
		}
		verdicts[r.Verdict]++
		verdict := string(r.Verdict)
		if r.Reason != "" {
			verdict += ":" + string(r.Reason)
		}
		results = append(results, r.Service+"@"+r.TargetVersion+"="+verdict)
		if r.CleanupError != "" {
			attrs["bot.deploy_check.cleanup"] = "failed"
			if activity.IsActivity(ctx) {
				activity.GetLogger(ctx).Error("확인 Job을 지우지 못함", "service", r.Service, "error", r.CleanupError)
			}
		}
	}
	for _, i := range o.Ignored {
		reason := i.Reason
		if i.Service != "" {
			reason = i.Service + "=" + reason
		}
		ignored = append(ignored, reason)
	}
	attrs["bot.deploy_check.passed"] = verdicts[run.Pass]
	attrs["bot.deploy_check.failed"] = verdicts[run.Fail]
	attrs["bot.deploy_check.undecidable"] = verdicts[run.Undecidable]
	if len(results) > 0 {
		attrs["bot.deploy_check.results"] = strings.Join(results, ",")
	}
	if len(ignored) > 0 {
		attrs["bot.deploy_check.ignored"] = strings.Join(ignored, ",")
	}
	if verdicts[run.Undecidable] > 0 {
		attrs[record.ExecutionStatus] = "undecidable"
	}
	return attrs, nil
}
