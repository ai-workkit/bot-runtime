package dispatch

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.temporal.io/api/serviceerror"

	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/task"
)

func large(channel string) event.Received {
	return mention(channel, `,"files":"`+strings.Repeat("x", task.MaxBodyBytes)+`"`)
}

// claims는 쓴 본문을 남기는 저장소다. fail이 남아 있으면 그 오류를 차례로 돌려준다.
type claims struct {
	ids    []string
	bodies [][]byte
	fail   []error
}

func (c *claims) put(_ context.Context, id string, body []byte) (*task.BodyRef, error) {
	c.ids, c.bodies = append(c.ids, id), append(c.bodies, slices.Clone(body))
	if len(c.fail) > 0 {
		err := c.fail[0]
		c.fail = c.fail[1:]
		return nil, err
	}
	return &task.BodyRef{URI: "s3://claims/claim/" + id, SHA256: strings.Repeat("a", 64), Size: int64(len(body))}, nil
}

func largeFixture(t *testing.T, d *Definitions, c *claims, received ...event.Received) *fixture {
	t.Helper()
	d.AllowLargeBodies()
	f := newFixture(t, d.Index(), received...)
	f.Claim = c.put
	return f
}

func TestDispatcher_ClaimsLargeBody(t *testing.T) {
	d := open300(t)
	synctest.Test(t, func(t *testing.T) {
		c := &claims{}
		f := largeFixture(t, d, c, large("C001"), mention("C002", ""))
		f.runFor(t, time.Second/2)
		if len(f.temporal.calls) != 2 || f.inbox.cursor != 2 {
			t.Fatalf("시작 %d번, 커서 %d", len(f.temporal.calls), f.inbox.cursor)
		}
		got := f.temporal.calls[0].args[0].(task.Task).Input
		if got.Body != nil || got.BodyRef == nil || got.BodyRef.URI != "s3://claims/claim/bot-001:slack:key-1" {
			t.Errorf("큰 본문의 작업: 본문 %d바이트, 참조 %+v", len(got.Body), got.BodyRef)
		}
		if small := f.temporal.calls[1].args[0].(task.Task).Input; small.Body == nil || small.BodyRef != nil {
			t.Errorf("작은 본문의 작업 %+v", small)
		}
		if !slices.Equal(c.ids, []string{"bot-001:slack:key-1"}) || string(c.bodies[0]) != string(f.inbox.rows[0].Event.Body) {
			t.Errorf("쓴 객체 %v", c.ids)
		}
	})
}

// 쓰지 못하면 시작하지도 커서를 옮기지도 않는다. 시작만 실패하면 쓴 객체를 다시 쓴다.
func TestDispatcher_ClaimRetries(t *testing.T) {
	d := open300(t)
	synctest.Test(t, func(t *testing.T) {
		c := &claims{fail: []error{errors.New("저장소 연결 실패")}}
		f := largeFixture(t, d, c, large("C001"))
		f.temporal.answer = func(context.Context, string, time.Duration) error {
			if len(f.temporal.calls) < 3 {
				return serviceerror.NewUnavailable("연결 실패")
			}
			return nil
		}
		f.runFor(t, time.Second/2)
		if len(f.temporal.calls) != 0 || f.inbox.cursor != 0 {
			t.Fatalf("본문을 쓰지 못했는데 시작 %d번, 커서 %d", len(f.temporal.calls), f.inbox.cursor)
		}
		f.runFor(t, time.Minute)
		if len(f.temporal.calls) != 3 || f.inbox.cursor != 1 {
			t.Errorf("시작 %d번, 커서 %d", len(f.temporal.calls), f.inbox.cursor)
		}
		if len(c.ids) != 2 {
			t.Errorf("쓰기를 %d번 함, 기대값은 실패 한 번과 성공 한 번", len(c.ids))
		}
		if f.claimed != nil {
			t.Error("페이지를 끝냈는데 참조를 들고 있음")
		}
	})
}

func TestDispatcher_BlockedBotClaimsNothing(t *testing.T) {
	d := open300(t)
	synctest.Test(t, func(t *testing.T) {
		c := &claims{}
		f := largeFixture(t, d, c, large("C001"))
		f.Blocked = func(context.Context, string) bool { return true }
		f.runFor(t, time.Second/2)
		if len(c.ids) != 0 || len(f.temporal.calls) != 0 || f.inbox.cursor != 1 {
			t.Errorf("쓰기 %v, 시작 %d번, 커서 %d", c.ids, len(f.temporal.calls), f.inbox.cursor)
		}
	})
}

// 전용 워커는 body_ref를 읽지 못하므로 저장소가 있어도 지금처럼 거절한다.
func TestRoute_ExternalRejectsLargeBody(t *testing.T) {
	d := open300(t)
	d.AllowLargeBodies()
	d.Index().bots["bot-001"].Kind = "external"
	r := route(t, d.Index(), large("C001"))
	if len(r.Tasks) != 0 || len(r.Rejected) != 1 || !errors.Is(r.Rejected[0].Err, task.ErrBodyTooLarge) {
		t.Errorf("작업 %d개, 거절 %+v", len(r.Tasks), r.Rejected)
	}
}

func TestDefinitions_ReloadKeepsLargeBodies(t *testing.T) {
	d := open300(t)
	d.AllowLargeBodies()
	write(t, filepath.Join(d.dir, "runtime.yaml"), "max_total_concurrency: 301\n")
	if changed, err := d.Reload(); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if r := route(t, d.Index(), large("C001")); len(r.Tasks) != 1 {
		t.Errorf("정의를 다시 읽은 뒤 거절 %+v", r.Rejected)
	}
}
