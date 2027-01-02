package querytoken

import (
	"context"
	"crypto/hpke"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"

	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/internal/runtask"
	"github.com/ai-workkit/bot-runtime/wltoken"
)

// Minter는 토큰을 만들어 감싸는 활동이다. 서명 키를 가지므로 디스패처에서만 만든다.
// 영값의 활동은 ErrTypeUnconfigured로 끝난다. 켜려면 모든 필드를 채운다.
type Minter struct {
	Signer   *wltoken.Signer
	History  runtask.History         // client.Client
	Payloads converter.DataConverter // 실행 기록을 읽을 변환기. (*codec.Codec).DataConverter
	Index    func() *dispatch.Index  // 부를 때마다 지금 정의를 준다
}

// Register는 활동을 schedule.TaskQueue의 워커에 등록한다.
func (m *Minter) Register(r worker.ActivityRegistry) {
	r.RegisterActivityWithOptions(func(ctx context.Context, publicKey []byte) ([]byte, error) {
		return m.mint(ctx, activity.GetInfo(ctx), publicKey)
	}, activity.RegisterOptions{Name: Activity})
}

// mint는 봇, 버전, 요청자, 시작 시각을 실행 기록에서 읽는다. 인자에는 공개 키만 있어 워커가 다른 봇이나 사람을 고를 수 없다.
func (m *Minter) mint(ctx context.Context, info activity.Info, publicKey []byte) ([]byte, error) {
	if m.Signer == nil {
		return nil, fail(ErrTypeUnconfigured, "디스패처에서 질의 토큰을 켜지 않음")
	}
	key, err := readKey(publicKey)
	if err != nil {
		return nil, err
	}
	reading, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	run := info.WorkflowExecution
	history := runtask.Reader{History: m.History, Payloads: m.Payloads}
	t, err := history.Task(reading, run)
	if err != nil {
		return nil, refused(err)
	}
	if !strings.HasPrefix(run.ID, t.BotID+":") { // 예약 작업에는 워크플로 ID와 비교할 task_id가 없다
		return nil, fail(ErrTypeRun, "다른 봇의 실행")
	}
	index := m.Index()
	bot := index.Bot(t.BotID)
	if bot == nil || index.Version(t.BotID) != t.BotVersion { // 배포 중에는 다른 레플리카가 이 버전을 읽었을 수 있다
		return nil, temporal.NewApplicationError(fmt.Sprintf("디스패처의 정의에 없음: %s@%s", t.BotID, t.BotVersion), ErrTypeVersion)
	}
	if bot.Kind != "declarative" && bot.Kind != "handler" { // 에이전트와 전용 워커에는 토큰을 둘 곳이 정해지지 않았다
		return nil, fail(ErrTypeRun, "질의 토큰을 받지 않는 kind: %s", bot.Kind)
	}
	queue, err := index.Queue(t.BotID)
	if err != nil {
		return nil, fail(ErrTypeRun, "봇의 작업 큐가 없음")
	}
	started, err := history.FirstOn(reading, run, queue)
	if err != nil {
		return nil, refused(err)
	}
	now := time.Now()
	if started.After(now) { // 서버의 시계가 앞설 수 있다
		started = now
	}
	token, err := m.Signer.Mint(wltoken.Request{
		Task: t, Bot: bot, Version: t.BotVersion, Scope: wltoken.ScopeQuery, StartedAt: started,
	}, now)
	switch {
	case errors.Is(err, wltoken.ErrRunOver):
		return nil, fail(ErrTypeTimeout, "실행의 시간이 끝나 토큰을 만들 수 없음")
	case err != nil:
		return nil, fail(ErrTypeRun, "토큰을 만들 수 없음: %v", err)
	}
	return hpke.Seal(key, kdf, aead, binding(run, t.BotID), []byte(token.Compact()))
}

// refused는 다시 읽어도 같은 거부만 다시 시도하지 않는 오류로 바꾼다.
func refused(err error) error {
	if r, ok := errors.AsType[*runtask.RefusedError](err); ok {
		return fail(ErrTypeRun, "%s", r.Reason)
	}
	return fmt.Errorf("querytoken: %w", err)
}
