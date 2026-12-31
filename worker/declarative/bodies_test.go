package declarative

import (
	"context"
	"strings"
	"testing"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/ai-workkit/bot-runtime/model"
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
	dir := bots(t)
	address, _ := proxy(t, "")
	j := job(t, dir)
	inline := &script{replies: []func() (model.Response, error){says("답")}}
	if _, err := execute(t, dir, address, inline, j); err != nil {
		t.Fatal(err)
	}
	bodies := &store{body: string(j.Input.Body)}
	j.Input.Body, j.Input.BodyRef = nil, &task.BodyRef{URI: "s3://claims/claim/K", SHA256: strings.Repeat("a", 64), Size: 1}
	read := func(m model.Client) error {
		t.Helper()
		runner, err := New(Config{
			BotsDir: dir, Queue: queue, Models: map[string]model.Client{"anthropic": m, "in-house": m}, ToolProxy: address,
			Slots: new(held), Daily: new(meter), Bodies: bodies,
		})
		if err != nil {
			t.Fatal(err)
		}
		env := new(testsuite.WorkflowTestSuite).NewTestActivityEnvironment()
		runner.Register(env)
		_, err = env.ExecuteActivity(ActivityName, "holder-1", j)
		return err
	}
	loaded := &script{replies: []func() (model.Response, error){says("답")}}
	if err := read(loaded); err != nil {
		t.Fatal(err)
	}
	if got, want := loaded.requests[0].Messages[0].Text, inline.requests[0].Messages[0].Text; got != want || !strings.Contains(got, "배포는 언제?") {
		t.Errorf("모델이 받은 글 %q, 기대값 %q", got, want)
	}

	bodies.err = temporal.NewApplicationError("읽지 못함", "claim_read")
	uncalled := &script{}
	_ = failed(t, read(uncalled), "claim_read", true)
	if len(uncalled.requests) != 0 {
		t.Error("본문을 읽지 못했는데 모델을 부름")
	}
}
