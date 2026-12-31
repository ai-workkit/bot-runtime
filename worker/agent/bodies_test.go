package agent

import (
	"context"
	"strings"
	"testing"

	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-runtime/task"
)

// store는 body_ref마다 정한 본문이나 오류를 주는 저장소다.
type store struct {
	body string
	err  error
	refs []task.BodyRef
}

func (s *store) Body(_ context.Context, ref task.BodyRef) ([]byte, error) {
	s.refs = append(s.refs, ref)
	return []byte(s.body), s.err
}

func TestRun_LoadsBodyRef(t *testing.T) {
	f := setup(t, scenario{CLI: "ok"})
	bodies := &store{body: `{"text":"저장소의 질문"}`}
	f.config.Bodies = bodies
	r := f.runner(t)
	j := job(r)
	j.Input.Body, j.Input.BodyRef = nil, &task.BodyRef{URI: "s3://claims/claim/K", SHA256: strings.Repeat("a", 64), Size: 1}
	if _, err := f.execute(t, r, j); err != nil {
		t.Fatal(err)
	}
	if got := f.seen(t); !strings.Contains(got.Stdin, "저장소의 질문") {
		t.Errorf("CLI가 받은 프롬프트 %q", got.Stdin)
	}
}

func TestRun_BodyRefFailures(t *testing.T) {
	for name, c := range map[string]struct {
		bodies task.Bodies
		kind   string
		retry  bool
	}{
		"저장소 설정 없음": {nil, ErrTypeTask, false},
		"읽지 못함":     {&store{err: temporal.NewApplicationError("읽지 못함", "claim_read")}, "claim_read", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, scenario{CLI: "ok"})
			f.config.Bodies = c.bodies
			r := f.runner(t)
			j := job(r)
			j.Input.Body, j.Input.BodyRef = nil, &task.BodyRef{URI: "s3://claims/claim/K", SHA256: strings.Repeat("a", 64), Size: 1}
			_, err := f.execute(t, r, j)
			wantFailure(t, err, c.kind, c.retry)
			if f.seen(t) != nil {
				t.Error("본문을 읽지 못했는데 CLI를 띄움")
			}
		})
	}
}
