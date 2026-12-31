package publish

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ai-workkit/bot-runtime/inbox"
	"github.com/ai-workkit/bot-runtime/task"
)

// 디스패처가 큰 본문을 객체 저장소에 두고 시작한 실행의 답도 부른 자리에 올라간다.
func TestPublishOutput_LargeEvent(t *testing.T) {
	slack := serve(t, func(w http.ResponseWriter, _ request) {
		answerSlack(w, `{"ok":true,"channel":"C0ROOM","ts":"1.000001"}`)
	})
	e := slackEvent("Ev1", room)
	e.Body = []byte(strings.TrimSuffix(string(e.Body), "}") + `,"pad":"` + strings.Repeat("x", task.MaxBodyBytes) + `"}`)
	p := publisher(t, map[string]string{"answer-bot": answerBot}, fakeInbox{e}, slack, nil)
	routed, err := p.Index.RouteStarted(inbox.Page{Rows: []inbox.Row{{ID: 1, Event: e}}})
	if err != nil || len(routed.Tasks) != 1 {
		t.Fatalf("작업 %+v, 오류 %v", routed, err)
	}
	started := routed.Tasks[0]
	started.Input.Body, started.Input.BodyRef = nil, &task.BodyRef{URI: "s3://claims/claim/K", SHA256: strings.Repeat("a", 64), Size: 1}
	if ref, err := p.PublishOutput(t.Context(), started, output(t, started, "답")); err != nil || ref != "C0ROOM/1.000001" {
		t.Errorf("%q %v", ref, err)
	}
	if again, err := p.Index.Route(inbox.Page{Rows: []inbox.Row{{ID: 1, Event: e}}}); err != nil || len(again.Rejected) != 1 {
		t.Errorf("저장소 설정이 없는 색인이 큰 본문의 작업을 만듦: %+v, %v", again, err)
	}
}
