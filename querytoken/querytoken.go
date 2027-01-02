// Package querytoken은 온톨로지 질의에 쓸 토큰을 실행마다 디스패처에서 받아 온다.
// 봇의 활동이 일회용 공개 키를 내면 디스패처가 그 키로 토큰을 감싸 돌려준다. 실행 기록에는 감싼 값만 남는다.
// 계약은 docs/design/tasks/rt-querytoken.md.
package querytoken

import (
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/ai-workkit/bot-runtime/schedule"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/wltoken"
)

const (
	// Activity는 디스패처의 발급 활동이다. 인자는 공개 키, 결과는 감싼 토큰이다.
	Activity = "query_token.mint"
	// Update는 봇의 활동이 자기 워크플로에 토큰을 부탁하는 Workflow Update다. 인자와 결과는 Activity와 같다.
	Update = "query_token"
)

// ApplicationError의 종류. ErrTypeVersion만 다시 시도한다.
const (
	ErrTypeUnconfigured = "query_token_unconfigured" // 디스패처에서 켜지 않음
	ErrTypeRequest      = "query_token_request"      // 공개 키가 아님
	ErrTypeRun          = "query_token_run"          // 디스패처가 시작한 실행이 아니거나 질의 토큰을 받을 수 없는 실행
	ErrTypeVersion      = "query_token_version"      // 디스패처가 읽은 정의에 없는 봇이나 버전
	ErrTypeTimeout      = "query_token_timeout"      // 실행의 시간이 끝남
	ErrTypeClosed       = "query_token_closed"       // 봇의 활동이 돌고 있지 않음
)

// 측정값이 아닌 설계 값이다.
const (
	attemptTimeout = 10 * time.Second
	readTimeout    = 5 * time.Second
	// mintWait는 정의를 늦게 읽은 디스패처(30초마다 다시 읽음)를 기다리는 시간이다.
	mintWait = time.Minute
	// askWait는 봇의 활동이 기다리는 시간이다. 워크플로 태스크가 도는 시간을 더한다.
	askWait = mintWait + 30*time.Second
)

// 감싸는 방식. 토큰이 길어도 하루 안에 만료되므로 양자내성 KEM은 쓰지 않는다.
var (
	kem  = hpke.DHKEM(ecdh.X25519())
	kdf  = hpke.HKDFSHA256()
	aead = hpke.AES256GCM()
)

// binding은 감싼 토큰을 실행 하나에 묶는 HPKE info다. 다른 실행의 것을 옮겨 오면 풀리지 않는다.
func binding(run workflow.Execution, botID string) []byte {
	return []byte(strings.Join([]string{"bot-runtime query_token v1", run.ID, run.RunID, botID}, "\x00"))
}

// Serve는 봇의 활동이 도는 동안 Update를 받는다. 활동을 부르기 바로 전에 부르고, 끝나면 stop을 부른다.
// 이력에 이벤트를 더하지 않아 토큰을 부탁하지 않는 실행의 이력은 그대로다.
func Serve(ctx workflow.Context) (stop func(), err error) {
	open := true
	err = workflow.SetUpdateHandlerWithOptions(ctx, Update, func(ctx workflow.Context, publicKey []byte) ([]byte, error) {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			TaskQueue:              schedule.TaskQueue,
			StartToCloseTimeout:    attemptTimeout,
			ScheduleToCloseTimeout: mintWait,
			RetryPolicy:            &temporal.RetryPolicy{MaximumInterval: 10 * time.Second},
		})
		var sealed []byte
		err := workflow.ExecuteActivity(ctx, Activity, publicKey).Get(ctx, &sealed)
		if app, ok := errors.AsType[*temporal.ApplicationError](err); ok { // 활동 오류로 감싼 채 두면 받는 쪽이 종류를 읽지 못한다
			return nil, app
		}
		return sealed, err
	}, workflow.UpdateHandlerOptions{
		// 거부한 요청은 이력에 남지 않는다
		Validator: func(_ workflow.Context, publicKey []byte) error {
			if !open {
				return fail(ErrTypeClosed, "봇의 활동이 끝난 실행")
			}
			_, err := readKey(publicKey)
			return err
		},
		// 부탁한 활동이 먼저 끝나면 받을 곳이 없다
		UnfinishedPolicy: workflow.HandlerUnfinishedPolicyAbandon,
	})
	return func() { open = false }, err
}

// Updater는 Workflow Update를 보낸다. client.Client가 구현한다.
type Updater interface {
	UpdateWorkflow(ctx context.Context, options client.UpdateWorkflowOptions) (client.WorkflowUpdateHandle, error)
}

// Ask는 봇의 활동 안에서 이 실행의 토큰을 받는 함수다. 부를 때마다 새 키를 만들고, 비밀 키는 이 프로세스의 메모리에만 있다.
func Ask(c Updater) func(ctx context.Context, t task.Task) (wltoken.Token, error) {
	return func(ctx context.Context, t task.Task) (wltoken.Token, error) {
		run := activity.GetInfo(ctx).WorkflowExecution
		ctx, cancel := context.WithTimeout(ctx, askWait)
		defer cancel()
		key, err := kem.GenerateKey()
		if err != nil {
			return wltoken.Token{}, err
		}
		answer, err := c.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
			WorkflowID: run.ID, RunID: run.RunID, UpdateName: Update,
			Args: []any{key.PublicKey().Bytes()}, WaitForStage: client.WorkflowUpdateStageCompleted,
		})
		if err != nil {
			return wltoken.Token{}, err
		}
		var sealed []byte
		if err := answer.Get(ctx, &sealed); err != nil {
			return wltoken.Token{}, err
		}
		compact, err := hpke.Open(key, kdf, aead, binding(run, t.BotID), sealed)
		if err != nil {
			return wltoken.Token{}, errors.New("querytoken: 이 실행의 키로 풀리지 않는 토큰")
		}
		return wltoken.Receive(string(compact))
	}
}

func readKey(publicKey []byte) (hpke.PublicKey, error) {
	key, err := kem.NewPublicKey(publicKey)
	if err != nil {
		return nil, fail(ErrTypeRequest, "X25519 공개 키가 아님: %d바이트", len(publicKey))
	}
	return key, nil
}

func fail(kind, format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), kind, nil)
}
