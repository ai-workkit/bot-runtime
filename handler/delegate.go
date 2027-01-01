package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/ai-workkit/bot-runtime/runrecord"
)

// 에이전트에 맡길 일과 답의 크기 상한. 둘 다 Temporal 이력에 남는다. 측정값이 아닌 설계 값이다.
const (
	maxPromptBytes = 64 << 10
	maxSchemaBytes = 16 << 10
	// MaxAnswerBytes는 에이전트 활동이 돌려주는 답의 상한이다.
	MaxAnswerBytes = 64 << 10
)

// AgentJob은 처리기가 에이전트에 맡기는 일이다. CLI, 모델, 도구, 샌드박스 정책은 정의에서만 정한다.
type AgentJob struct {
	Prompt       string `json:"prompt"`        // CLI의 표준 입력 전체. 런타임은 이벤트 본문을 덧붙이지 않는다
	AnswerSchema string `json:"answer_schema"` // 답의 JSON Schema
}

func (j AgentJob) check() error {
	switch {
	case j.Prompt == "" || len(j.Prompt) > maxPromptBytes || !utf8.ValidString(j.Prompt):
		return fmt.Errorf("handler: 에이전트에 넘길 글은 1~%d바이트의 UTF-8이어야 함", maxPromptBytes)
	case len(j.AnswerSchema) > maxSchemaBytes || !jsontext.Value(j.AnswerSchema).IsValid():
		return fmt.Errorf("handler: 답의 형식은 %d바이트 이하의 JSON이어야 함", maxSchemaBytes)
	}
	return nil
}

// Digest는 답이 어느 일의 것인지 가리는 값이다.
func (j AgentJob) Digest() string {
	sum := sha256.Sum256([]byte(j.AnswerSchema + "\x00" + j.Prompt))
	return hex.EncodeToString(sum[:])
}

// AgentAnswer는 에이전트 활동이 형식을 확인한 답이다.
// Partial은 에이전트 실행의 기록이다. 워크플로가 떼어 내므로 처리기에는 가지 않는다.
type AgentAnswer struct {
	runrecord.Partial
	Job   string         `json:"job"` // AgentJob.Digest
	Value jsontext.Value `json:"value"`
}

var (
	// ErrDelegated는 일을 맡겼다는 뜻이다. 처리기는 이 오류나 이 오류를 %w로 감싼 것을 돌려주고 끝난다.
	ErrDelegated = errors.New("handler: 에이전트에 일을 맡김")
	// ErrNoAgent는 정의에 agent가 없는 처리기가 일을 맡기려 할 때의 오류다.
	ErrNoAgent = errors.New("handler: 정의에 agent가 없어 에이전트를 부를 수 없음")
	errOneJob  = errors.New("handler: 실행 하나가 맡길 수 있는 일은 하나이고, 다시 불린 처리기는 같은 일을 맡겨야 함")
)

type delegationKey struct{}

// delegation은 처리기를 한 번 부르는 동안의 위임 상태다.
type delegation struct {
	allowed bool
	answer  *AgentAnswer // 답을 들고 다시 부른 때만 있다
	asked   *AgentJob
	read    bool
}

// Delegate는 정의의 agent로 에이전트를 한 번 실행하고 AnswerSchema에 맞는 답을 돌려준다.
//
// 처음에는 ErrDelegated를 돌려준다. 처리기가 그 오류로 끝나면 워크플로가 에이전트를 실행하고 처리기를 처음부터 다시 부른다.
// 그때 같은 일을 맡기면 답이 나온다. 그래서 Prompt에는 부를 때마다 달라지는 값(시각, 난수)을 넣지 않는다.
// 답을 쓴 출력은 Result.ReadOrigins에 task.OriginAgentSandbox를 적는다. 에이전트가 실패하면 처리기를 다시 부르지 않고 실행이 실패한다.
func Delegate(ctx context.Context, j AgentJob) (jsontext.Value, error) {
	d, ok := ctx.Value(delegationKey{}).(*delegation)
	if !ok || !d.allowed {
		return nil, ErrNoAgent
	}
	if err := j.check(); err != nil {
		return nil, err
	}
	if d.answer != nil {
		if d.answer.Job != j.Digest() {
			return nil, errOneJob
		}
		d.read = true
		return d.answer.Value.Clone(), nil
	}
	if d.asked != nil && *d.asked != j {
		return nil, errOneJob
	}
	d.asked = &j
	return nil, ErrDelegated
}

// Discard는 에이전트의 답을 들고 다시 불린 처리기가 그 답을 쓰지 않고 끝낼 때 부른다. 부르지 않으면 답을 빠뜨린 것으로 보고 실패한다.
// 버린 답이 있으면 참이고, 출력에는 답을 쓴 때와 같이 task.OriginAgentSandbox를 적는다.
func Discard(ctx context.Context) bool {
	d, ok := ctx.Value(delegationKey{}).(*delegation)
	if !ok || d.answer == nil {
		return false
	}
	d.read = true
	return true
}
