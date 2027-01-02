package publish

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

// Interject는 날짜를 나누지 않고 센다. 실제 표의 날짜와 동시 게시는 통합 테스트가 본다.
func (m *memory) Interject(_ context.Context, c claim, room string, limit int) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock() // 세는 것과 차지하는 것을 한 번에 한다. 실제 표는 방마다 잠근다
	used := 0
	for key := range m.refs {
		if m.rooms[key] == room {
			used++
		}
	}
	_, taken := m.refs[c.key]
	if !taken && used >= limit {
		return "", false, &limitError{room, limit}
	}
	if m.rooms == nil {
		m.rooms = map[string]string{}
	}
	m.rooms[c.key] = room
	return m.claim(c)
}

// interjecting은 같은 방의 부름과 부르지 않은 글을 모두 받는 봇 셋의 색인이다. rooms는 설정의 interject_rooms이고 비면 넣지 않는다.
func interjecting(t *testing.T, rooms string) *dispatch.Index {
	t.Helper()
	dir, settings := t.TempDir(), filepath.Join(t.TempDir(), "settings.json")
	text := `{"slack_apps": {"chat": "A0CHAT"}, "values": {"rooms": ["` + room + `", "` + otherRoom + `"]}}`
	if rooms != "" {
		text = strings.Replace(text, `"values"`, `"interject_rooms": `+rooms+`, "values"`, 1)
	}
	files := map[string]string{settings: text, filepath.Join(dir, "runtime.yaml"): "max_total_concurrency: 8\n"}
	for i := range 3 {
		id := fmt.Sprintf("bot-%d", i+1)
		files[filepath.Join(dir, id, "bot.yaml")] = `id: ` + id + `
kind: handler
entry: answer
actions: []
triggers:
  - {source: slack, app: chat, events: [app_mention, message.channels], filter: {channels: [config.rooms]}}
output: {publish: origin, max_chars: 200, link_hosts: []}` + definitionTail
	}
	for file, data := range files {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	defs, err := dispatch.OpenDefinitions(dir, settings)
	if err != nil {
		t.Fatal(err)
	}
	return defs.Index()
}

func message(id, channel string) event.Event {
	e := slackEvent(id, channel)
	e.Type = "message.channels"
	return e
}

// interjectPublisher는 봇 셋이 events에 답하는 게시기와 그 작업이다. 작업은 이벤트마다 봇 셋의 것이 차례로 있다.
func interjectPublisher(t *testing.T, rooms string, slack *server, events ...event.Event) (*Publisher, []task.Task) {
	t.Helper()
	p := publisher(t, map[string]string{"answer-bot": answerBot}, events, slack, nil)
	p.Index = interjecting(t, rooms)
	from := tasks(t, p)
	if len(from) != 3*len(events) {
		t.Fatalf("작업 %d개", len(from))
	}
	return p, from
}

func postOK(t *testing.T) *server {
	return serve(t, func(w http.ResponseWriter, _ request) {
		answerSlack(w, `{"ok":true,"channel":"C0ROOM","ts":"1.000001"}`)
	})
}

func wantLimit(t *testing.T, err error) {
	t.Helper()
	if _, ok := errors.AsType[*limitError](err); !ok {
		t.Errorf("오류 %v, 기대값은 끼어들기 상한", err)
	}
}

func TestPublishOutput_InterjectLimitCountsAllBots(t *testing.T) {
	slack := postOK(t)
	p, from := interjectPublisher(t, `{"`+room+`": 2, "`+otherRoom+`": 1}`, slack, message("Ev1", room), message("Ev2", otherRoom), slackEvent("Ev3", room))
	post := func(j task.Task) error {
		_, err := p.PublishOutput(t.Context(), j, output(t, j, "답"))
		return err
	}
	for _, j := range []task.Task{from[0], from[1], from[0]} { // 이미 올린 글을 다시 부르는 것은 세지 않는다
		if err := post(j); err != nil {
			t.Fatal(err)
		}
	}
	err := post(from[2])
	wantLimit(t, err)
	var app *temporal.ApplicationError
	if _, err := finish("", runrecord.Partial{}, err); !errors.As(err, &app) || app.Type() != "limit_reached" || !app.NonRetryable() {
		t.Errorf("활동의 오류 %v", err)
	}
	if n := len(slack.posts()); n != 2 {
		t.Errorf("상한 2인 방에 %d개 올림", n)
	}
	if err := post(from[3]); err != nil {
		t.Errorf("다른 방: %v", err)
	}
	for _, j := range from[6:] { // 사람이 부른 답은 상한과 관계없다
		if err := post(j); err != nil {
			t.Errorf("%s: %v", j.TaskID, err)
		}
	}
}

func TestPublishOutput_InterjectRoomNotAllowed(t *testing.T) {
	slack := postOK(t)
	p, from := interjectPublisher(t, `{"`+otherRoom+`": 5}`, slack, message("Ev1", room))
	_, err := p.PublishOutput(t.Context(), from[0], output(t, from[0], "답"))
	wantLimit(t, err)
	if len(slack.posts()) != 0 {
		t.Error("허용하지 않은 방에 올림")
	}
}

// 상한을 설정하지 않은 게시기는 지금처럼 올린다. 빈 설정은 어느 방에도 끼어들지 않는다는 뜻이다.
func TestPublishOutput_InterjectUnconfigured(t *testing.T) {
	for rooms, posted := range map[string]int{"": 3, "{}": 0} {
		slack := postOK(t)
		p, from := interjectPublisher(t, rooms, slack, message("Ev1", room))
		for _, j := range from {
			_, _ = p.PublishOutput(t.Context(), j, output(t, j, "답"))
		}
		if n := len(slack.posts()); n != posted {
			t.Errorf("설정 %q에서 %d개 올림, 기대값 %d", rooms, n, posted)
		}
	}
}

// 보내지 않은 것이 확실한 글은 자리를 돌려놓고, 올라갔는지 모르는 글은 센다.
func TestPublishOutput_InterjectFailures(t *testing.T) {
	for name, c := range map[string]struct {
		answer func(w http.ResponseWriter)
		left   bool
	}{
		"거부":     {func(w http.ResponseWriter) { answerSlack(w, `{"ok":false,"error":"not_in_channel"}`) }, true},
		"결과를 모름": {func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			slack := serve(t, func(w http.ResponseWriter, _ request) {
				if calls.Add(1) == 1 {
					c.answer(w)
					return
				}
				answerSlack(w, `{"ok":true,"channel":"C0ROOM","ts":"1.000001"}`)
			})
			p, from := interjectPublisher(t, `{"`+room+`": 1}`, slack, message("Ev1", room))
			if _, err := p.PublishOutput(t.Context(), from[0], output(t, from[0], "답")); err == nil {
				t.Fatal("실패하지 않음")
			}
			_, err := p.PublishOutput(t.Context(), from[1], output(t, from[1], "답"))
			if c.left && err != nil {
				t.Errorf("돌려놓은 자리에 올리지 못함: %v", err)
			}
			if !c.left {
				wantLimit(t, err)
			}
		})
	}
}

func TestPublishOutput_InterjectConcurrent(t *testing.T) {
	slack := postOK(t)
	p, from := interjectPublisher(t, `{"`+room+`": 2}`, slack, message("Ev1", room), message("Ev2", room), message("Ev3", room))
	var wait sync.WaitGroup
	for _, j := range from {
		o := output(t, j, "답")
		wait.Go(func() { _, _ = p.PublishOutput(t.Context(), j, o) })
	}
	wait.Wait()
	if n := len(slack.posts()); n != 2 {
		t.Errorf("상한 2인 방에 %d개 올림", n)
	}
}
