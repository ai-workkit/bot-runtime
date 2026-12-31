package publish

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-workkit/bot-approval/reqauth"

	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/task"
)

const (
	threadPost = `POST /chat.postMessage {"channel":"C0ROOM","thread_ts":"1798000000.000100","text":"%s","parse":"none","link_names":false,"unfurl_links":false,"unfurl_media":false}`
	directPost = `POST /chat.postMessage {"channel":"D0DIRECT","text":"%s","parse":"none","link_names":false,"unfurl_links":false,"unfurl_media":false}`
	openDirect = `POST /conversations.open {"users":"U0"}`
)

// slackRoom은 구성원을 두 쪽으로 나눠 주는 가짜 Slack이다. 방에는 요청자, 봇, 다른 워크스페이스에서 초대한 사람이 있다.
// answers에 메서드 이름이 있으면 그 답을 준다. 스레드에 올리는 글은 "thread"다.
func slackRoom(t *testing.T, answers map[string]string) *server {
	s, _ := changingRoom(t, answers)
	return s
}

// changingRoom의 둘째 값은 답을 바꾸는 함수다. 빈 답은 원래 답으로 돌린다.
func changingRoom(t *testing.T, answers map[string]string) (*server, func(method, body string)) {
	var changed sync.Map
	for method, body := range answers {
		changed.Store(method, body)
	}
	return serve(t, func(w http.ResponseWriter, r request) {
		path, query, _ := strings.Cut(strings.Fields(r.line)[1], "?")
		method := strings.TrimPrefix(path, "/")
		if r.auth != "Bearer test-token" {
			t.Errorf("%s: 토큰 %q", method, r.auth)
		}
		key := method
		if strings.Contains(r.body, "thread_ts") {
			key = "thread"
		}
		if body, _ := changed.Load(key); body != nil && body != "" {
			answerSlack(w, body.(string))
			return
		}
		switch method {
		case "conversations.members":
			switch query {
			case "channel=C0ROOM&cursor=&limit=200":
				answerSlack(w, `{"ok":true,"members":["U0","U0BOT"],"response_metadata":{"next_cursor":"next=="}}`)
			case "channel=C0ROOM&cursor=next%3D%3D&limit=200":
				answerSlack(w, `{"ok":true,"members":["W0GUEST"],"response_metadata":{"next_cursor":""}}`)
			default:
				t.Errorf("구성원 질의 %s", query)
			}
		case "users.info":
			user := strings.TrimPrefix(query, "user=")
			team := "T0"
			if user == "W0GUEST" {
				team = "T1OTHER"
			}
			answerSlack(w, fmt.Sprintf(`{"ok":true,"user":{"id":%q,"team_id":%q,"is_bot":%t}}`, user, team, user == "U0BOT"))
		case "conversations.open":
			answerSlack(w, `{"ok":true,"channel":{"id":"D0DIRECT"}}`)
		case "chat.postMessage":
			channel := room
			if strings.Contains(r.body, "D0DIRECT") {
				channel = "D0DIRECT"
			}
			answerSlack(w, `{"ok":true,"channel":"`+channel+`","ts":"2.000002"}`)
		default:
			t.Errorf("모르는 메서드 %s", r.line)
		}
	}), func(method, body string) { changed.Store(method, body) }
}

// roomPublisher는 온톨로지가 status와 body로 답하는 게시기다. 돌려준 함수는 온톨로지가 받은 본문이다.
func roomPublisher(t *testing.T, slack *server, status int, body string) (*Publisher, func() []string) {
	t.Helper()
	key, err := reqauth.ParseKey(strings.Repeat("0e", 32))
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	ontology := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if caller, err := reqauth.Verify(map[string][]reqauth.Key{"bot-runtime": {key}}, r, data, time.Now()); err != nil || caller != "bot-runtime" {
			t.Errorf("호출자 %q, 서명 확인 %v", caller, err)
		}
		if r.Method+" "+r.URL.Path != "POST /v1/authz/room-check" {
			t.Errorf("요청 %s %s", r.Method, r.URL.Path)
		}
		asked = append(asked, string(data))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(ontology.Close)
	p := publisher(t, map[string]string{"answer-bot": answerBot}, fakeInbox{slackEvent("Ev1", room)}, slack, nil)
	p.Slack["chat"].url += "/chat.postMessage" // notify도 같은 값이다
	if p.Rooms, err = NewRooms(signedhttp.Config{URL: ontology.URL, Key: key}); err != nil {
		t.Fatal(err)
	}
	return p, func() []string { ontology.Close(); return asked }
}

func evidenced(t *testing.T, from task.Task) task.Output {
	t.Helper()
	o, err := from.NewOutput(task.Result{Body: "답", EvidenceRefs: []string{"pr:123#45", "doc:678"}})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// sent는 보낸 POST를 순서대로 "<줄> <본문>"으로 돌려준다.
func sent(s *server) []string {
	var lines []string
	for _, r := range s.posts() {
		lines = append(lines, r.line+" "+r.body)
	}
	return lines
}

// 온톨로지가 방의 모두가 볼 수 있다고 답한 때만 방에 올린다.
func TestPublishOutput_Audience(t *testing.T) {
	private := []string{openDirect, fmt.Sprintf(directPost, "답"), fmt.Sprintf(threadPost, "개인 메시지로 보냄")}
	for name, c := range map[string]struct {
		status int
		body   string
		room   bool
	}{
		"모두 볼 수 있음":   {200, `{"audience":"room"}`, true},
		"일부만 볼 수 있음":  {200, `{"audience":"requester"}`, false},
		"판단하지 못함":     {503, `{"code":"room_unavailable"}`, false},
		"오류 코드와 room": {500, `{"audience":"room"}`, false},
		"리다이렉트":       {307, `{"audience":"room"}`, false},
		"읽을 수 없는 답":   {200, `<html>`, false},
		"빈 답":         {200, `{}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			slack := slackRoom(t, nil)
			p, asked := roomPublisher(t, slack, c.status, c.body)
			from := tasks(t, p)[0]
			want, ref := private, "D0DIRECT/2.000002"
			if c.room {
				want, ref = []string{fmt.Sprintf(threadPost, "답")}, "C0ROOM/2.000002"
			}
			for range 2 { // 다시 불러도 더 올리지 않는다
				if got, err := p.PublishOutput(t.Context(), from, evidenced(t, from)); err != nil || got != ref {
					t.Fatalf("%q %v", got, err)
				}
			}
			if got := sent(slack); !reflect.DeepEqual(got, want) {
				t.Errorf("보낸 요청 %q, 기대값 %q", got, want)
			}
			// 봇만 빼고, 초대한 사람은 자기 팀으로 넣는다.
			if got := asked(); !reflect.DeepEqual(got, []string{`{"members":["slack:T0/U0","slack:T1OTHER/W0GUEST"],"evidence":["pr:123#45","doc:678"]}`}) {
				t.Errorf("온톨로지에 물은 것 %q", got)
			}
		})
	}
}

// 온톨로지에 묻지 못했거나 구성원을 다 읽지 못했으면 방에 올리지 않는다.
func TestPublishOutput_AudienceUnknown(t *testing.T) {
	var many strings.Builder
	for i := range maxMembers + 1 {
		fmt.Fprintf(&many, `,"U%d"`, i)
	}
	for name, c := range map[string]struct {
		answers map[string]string
		change  func(p *Publisher)
	}{
		"온톨로지 설정 없음": {nil, func(p *Publisher) { p.Rooms = nil }},
		"온톨로지 무응답": {nil, func(p *Publisher) {
			closed := httptest.NewServer(nil)
			closed.Close()
			key, _ := reqauth.ParseKey(strings.Repeat("0e", 32))
			p.Rooms, _ = NewRooms(signedhttp.Config{URL: closed.URL, Key: key})
		}},
		"구성원 목록 거부": {map[string]string{"conversations.members": `{"ok":false,"error":"missing_scope"}`}, nil},
		"너무 많은 구성원": {map[string]string{"conversations.members": `{"ok":true,"members":[` + many.String()[1:] + `]}`}, nil},
		"사용자 조회 실패": {map[string]string{"users.info": `{"ok":false,"error":"ratelimited"}`}, nil},
		"다른 사용자의 답": {map[string]string{"users.info": `{"ok":true,"user":{"id":"U0OTHER","team_id":"T0"}}`}, nil},
		"팀이 없는 사용자": {map[string]string{"conversations.members": `{"ok":true,"members":["U0"]}`, "users.info": `{"ok":true,"user":{"id":"U0"}}`}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			slack := slackRoom(t, c.answers)
			p, _ := roomPublisher(t, slack, 200, `{"audience":"room"}`)
			if c.change != nil {
				c.change(p)
			}
			from := tasks(t, p)[0]
			if ref, err := p.PublishOutput(t.Context(), from, evidenced(t, from)); err != nil || ref != "D0DIRECT/2.000002" {
				t.Fatalf("%q %v", ref, err)
			}
		})
	}
}

// 근거가 없는 답은 온톨로지가 판단하지 않는다. 봇과의 개인 메시지에는 요청자뿐이다.
func TestPublishOutput_AudienceSkipped(t *testing.T) {
	slack := slackRoom(t, nil)
	p, asked := roomPublisher(t, slack, 200, `{"audience":"requester"}`)
	from := tasks(t, p)[0]
	if ref, err := p.PublishOutput(t.Context(), from, output(t, from, "답")); err != nil || ref != "C0ROOM/2.000002" {
		t.Errorf("근거가 없는 답: %q %v", ref, err)
	}
	direct := slackEvent("Ev2", "D0DIRECT")
	direct.Type = "message.im"
	p.Index = index(t, map[string]string{"answer-bot": strings.Replace(answerBot, "triggers:\n", "triggers:\n  - {source: slack, app: chat, events: [message.im]}\n", 1)})
	p.Inbox = fakeInbox{direct}
	from = tasks(t, p)[0]
	if ref, err := p.PublishOutput(t.Context(), from, evidenced(t, from)); err != nil || ref != "D0DIRECT/2.000002" {
		t.Errorf("개인 메시지: %q %v", ref, err)
	}
	if got := asked(); got != nil || len(slack.requests) != 2 {
		t.Errorf("온톨로지에 물은 것 %q, Slack 요청 %d개", got, len(slack.requests))
	}
}

// 예약 실행에는 요청자가 없다. 받을 사람을 고르지 않고 거부한다.
func TestPublishOutput_AudienceWithoutRequester(t *testing.T) {
	for body, ref := range map[string]string{`{"audience":"room"}`: "C0ROOM/2.000002", `{"audience":"requester"}`: ""} {
		slack := slackRoom(t, map[string]string{"conversations.members": `{"ok":true,"members":["U0"]}`})
		p, _ := roomPublisher(t, slack, 200, body)
		s := p.Index.Schedules()[0]
		from, err := task.FromSchedule(task.Run{
			Bot: s.Bot, Version: s.Version, Deadline: time.Now().Add(time.Hour), TraceParent: dispatch.NewTraceParent(),
		}, "daily", time.Now(), s.Trigger.PostTo)
		if err != nil {
			t.Fatal(err)
		}
		forged := from
		forged.OnBehalfOf = "slack:T0/U0" // 워커가 적은 요청자는 쓰지 않는다
		got, err := p.PublishOutput(t.Context(), forged, evidenced(t, from))
		if got != ref {
			t.Errorf("%s: %q %v", body, got, err)
		}
		if ref != "" {
			continue
		}
		wantRule(t, err, ruleAudience)
		if len(slack.posts()) != 0 {
			t.Errorf("보낸 요청 %q", sent(slack))
		}
		// 아무것도 올리지 않았으므로 결과를 모르는 게시로 남기지 않는다.
		_, err = p.PublishOutput(t.Context(), from, evidenced(t, from))
		wantRule(t, err, ruleAudience)
	}
}

// 개인 메시지를 보낸 뒤 방의 한 줄에 실패하면 한 줄만 다시 보낸다. 방을 열지 못했으면 처음부터 다시 한다.
func TestPublishOutput_AudienceRetries(t *testing.T) {
	slack, change := changingRoom(t, map[string]string{"conversations.open": `{"ok":false,"error":"internal_error"}`})
	p, _ := roomPublisher(t, slack, 200, `{"audience":"requester"}`)
	from := tasks(t, p)[0]
	try := func(retry bool) {
		t.Helper()
		_, err := p.PublishOutput(t.Context(), from, evidenced(t, from))
		if unsent, ok := err.(*sendError); !ok || unsent.retry != retry { //nolint:errorlint // 종류를 그대로 본다
			t.Fatalf("오류 %v", err)
		}
	}
	try(true)
	change("conversations.open", `{"ok":true,"channel":{"id":"C0OTHER"}}`) // 개인 메시지가 아닌 방
	try(false)
	change("conversations.open", `{"ok":false,"error":"user_not_found"}`)
	try(false)
	if got := sent(slack); len(got) != 3 {
		t.Fatalf("보낸 요청 %q", got)
	}
	change("conversations.open", "")
	change("thread", `{"ok":false,"error":"ratelimited"}`)
	try(true)
	change("thread", "")
	if ref, err := p.PublishOutput(t.Context(), from, evidenced(t, from)); err != nil || ref != "D0DIRECT/2.000002" {
		t.Fatalf("%q %v", ref, err)
	}
	notice := fmt.Sprintf(threadPost, "개인 메시지로 보냄")
	want := []string{openDirect, openDirect, openDirect, openDirect, fmt.Sprintf(directPost, "답"), notice, notice}
	if got := sent(slack); !reflect.DeepEqual(got, want) {
		t.Errorf("보낸 요청 %q", got)
	}
}

// 한 번 읽은 구성원은 다시 묻지 않는다. 방마다 모든 사람을 물으면 속도 제한에 걸린다.
func TestSlack_MembersOnce(t *testing.T) {
	slack := slackRoom(t, nil)
	p, _ := roomPublisher(t, slack, 200, `{"audience":"room"}`)
	for range 2 {
		if got, err := p.Slack["chat"].members(t.Context(), room); err != nil || len(got) != 2 {
			t.Fatalf("%q %v", got, err)
		}
	}
	if len(slack.requests) != 2+3+2 {
		t.Errorf("요청 %d개", len(slack.requests))
	}
}

// 도구가 돌려준 객체를 워커의 코드가 모두 모았다고 알 수 없는 답은, 온톨로지가 늘 모두 볼 수 있다고 답해도 방에 올리지 않는다.
func TestPublishOutput_UnlistedReads(t *testing.T) {
	const slackTrigger = "actions: []\ntriggers: [{source: slack, app: chat, events: [app_mention], filter: {channels: [config.rooms]}}]\n" +
		"output: {publish: origin, max_chars: 200, link_hosts: []}\nowner: platform-team\ntier: domain\nenabled: true\ndata_scope: internal\n" +
		"budget: {max_concurrency: 1, max_runs_per_day: 10, max_tokens_per_run: 1000, timeout: 1m, max_cost_per_day: 1}\n"
	const model = "prompt: {file: prompt.md}\nmodels: [{provider: example, name: example-model, reasoning_effort: medium}]\n"
	heads := map[string]string{
		"declarative": "kind: declarative\n" + model,
		"agent":       "kind: agent\nagent: {cli: claude-code, sandbox_policy: strict}\n" + model,
		"handler":     "kind: handler\nentry: answer\n" + model[strings.Index(model, "models:"):],
		"external":    "kind: external\nexternal: {runs_on: temporal}\n" + model[strings.Index(model, "models:"):],
	}
	read, listed := []string{task.ToolOrigin("read_issue")}, []string{"issue:I_kwDOexample"}
	sandbox, elsewhere := []string{task.OriginAgentSandbox}, []string{task.OriginExternalWorker}
	for name, c := range map[string]struct {
		kind, tools string
		result      task.Result
		room        bool
	}{
		"선언형: 도구를 부르지 않음":         {"declarative", "[read_issue]", task.Result{EvidenceComplete: true}, true},
		"선언형: 도구가 없는 정의":          {"declarative", "[]", task.Result{EvidenceComplete: true}, true},
		"선언형: 이 필드를 모르는 워커":       {"declarative", "[]", task.Result{}, true},
		"선언형: 객체를 모두 모음":          {"declarative", "[read_issue]", task.Result{ReadOrigins: read, EvidenceRefs: listed, EvidenceComplete: true}, true},
		"선언형: 근거를 비움":             {"declarative", "[read_issue]", task.Result{ReadOrigins: read}, false},
		"선언형: 근거를 일부만 모음":         {"declarative", "[read_issue]", task.Result{ReadOrigins: read, EvidenceRefs: listed}, false},
		"선언형: 실행 중에 정의에서 도구가 빠짐":  {"declarative", "[]", task.Result{ReadOrigins: read}, false},
		"에이전트: 도구가 없는 정의":         {"agent", "[]", task.Result{ReadOrigins: sandbox, EvidenceComplete: true}, true},
		"에이전트: 도구가 있는 정의":         {"agent", "[read_issue]", task.Result{ReadOrigins: sandbox}, false},
		"에이전트: 실행 중에 정의에서 도구가 빠짐": {"agent", "[]", task.Result{ReadOrigins: sandbox}, false},
		"처리기: 도구가 없는 정의":          {"handler", "[]", task.Result{EvidenceRefs: listed}, true},
		"처리기: 도구가 있는 정의":          {"handler", "[read_issue]", task.Result{EvidenceRefs: listed}, false},
		"처리기: 도구의 출처를 적음":         {"handler", "[]", task.Result{ReadOrigins: read}, false},
		"처리기: 모두 모았다고 적음":         {"handler", "[read_issue]", task.Result{ReadOrigins: read, EvidenceRefs: listed, EvidenceComplete: true}, false},
		"외부 워커: 도구가 없는 정의":        {"external", "[]", task.Result{ReadOrigins: elsewhere}, true},
		"외부 워커: 모두 모았다고 적음":       {"external", "[read_issue]", task.Result{ReadOrigins: elsewhere, EvidenceComplete: true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			slack := slackRoom(t, nil)
			p, _ := roomPublisher(t, slack, 200, `{"audience":"room"}`)
			p.Index = wholeIndex(t, map[string]string{"answer-bot": "id: answer-bot\n" + heads[c.kind] + "tools: " + c.tools + "\n" + slackTrigger})
			from := tasks(t, p)[0]
			c.result.Body = "답"
			o, err := from.NewOutput(c.result)
			if err != nil {
				t.Fatal(err)
			}
			want := "D0DIRECT/2.000002"
			if c.room {
				want = "C0ROOM/2.000002"
			}
			if got, err := p.PublishOutput(t.Context(), from, o); err != nil || got != want {
				t.Errorf("%q %v, 기대값 %q", got, err, want)
			}
		})
	}
}
