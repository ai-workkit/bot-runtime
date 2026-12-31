package handler_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-runtime/handler"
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

// 처리기는 본문을 작업에서 받았는지 저장소에서 읽었는지 알 필요가 없다.
func TestRun_LoadsBodyRef(t *testing.T) {
	dir := definitions(t)
	job := newTask(t, dir, time.Now().Add(time.Hour))
	want := string(job.Input.Body)
	ref := task.BodyRef{URI: "s3://claims/claim/K", SHA256: strings.Repeat("a", 64), Size: int64(len(want))}
	job.Input.Body, job.Input.BodyRef = nil, &ref
	var given *task.Input
	r := newRunner(t, dir, func(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
		given = t.Input
		return answer(ctx, t)
	})
	bodies := &store{body: want}
	r.Bodies = bodies
	if _, _, err := run(t, r, job); err != nil {
		t.Fatal(err)
	}
	if string(given.Body) != want || given.BodyRef != nil || given.BodyOrigin != job.Input.BodyOrigin {
		t.Errorf("처리기가 받은 본문 %+v", given)
	}
	if len(bodies.refs) != 1 || !reflect.DeepEqual(bodies.refs[0], ref) {
		t.Errorf("읽은 참조 %+v", bodies.refs)
	}

	// 읽지 못한 이유는 저장소가 정한 종류와 재시도 여부 그대로 남는다.
	given = nil
	r.Bodies = &store{err: temporal.NewApplicationError("읽지 못함", "claim_read")}
	_, _, err := run(t, r, job)
	_ = checkFailure(t, err, "claim_read", true)
	if given != nil {
		t.Error("본문을 읽지 못했는데 처리기를 부름")
	}
}
