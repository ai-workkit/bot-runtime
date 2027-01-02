package publish

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/bot-approval/card"
	"github.com/ai-workkit/bot-approval/signature"
	"go.temporal.io/sdk/testsuite"

	"github.com/ai-workkit/bot-runtime/registry"
	"github.com/ai-workkit/bot-runtime/task"
)

const (
	approvalRoom = "C0APPROVE"
	createIssue  = "6aa4853a8d67f1db" // registry/actions.json의 버전
	workBot      = `id: work-bot
kind: handler
entry: issue
actions: [create_issue]
triggers: [{source: slack, app: chat, events: [app_mention], filter: {channels: [config.rooms]}}]
output: {publish: origin, max_chars: 200, link_hosts: []}
`
)

// gateCard는 승인 게이트가 접수 응답으로 주는 것과 같은 카드를 만든다.
func gateCard(t *testing.T, from task.Task, reason string) ApprovalCard {
	t.Helper()
	return templateCard(t, from, reason, signature.CardTemplate)
}

func templateCard(t *testing.T, from task.Task, reason string, template int64) ApprovalCard {
	t.Helper()
	defs, err := cardDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	def, ok := defs.Get("create_issue", createIssue)
	if !ok {
		t.Fatal("create_issue 정의가 없음")
	}
	c := ApprovalCard{
		Task: from, ProposalID: "prop-0001", ActionType: def.Action, TypeVersion: def.Version, Target: repo, Reason: reason,
		Params: []byte(`{"labels":["p1"],"title":"느린 엔드포인트","tracker":"github","container":"` + repo + `"}`),
	}
	params := signature.Params{
		signature.StringParam("tracker", "github"), signature.StringParam("container", repo),
		signature.StringParam("title", "느린 엔드포인트"), signature.ListParam("labels", "p1"),
	}
	content, err := signature.NewCard(def, signature.CardInput{Target: repo, Reason: reason, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	content.Template = template
	c.Message, err = card.New(content, card.View{
		ProposalID: c.ProposalID, RequestedBy: "person:alice", Required: 1, ExpiresAt: time.Unix(vectorNow, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// proposed는 온톨로지가 gateCard의 제안에 답하는 상태다. more는 제안한 봇과 요청자다.
func proposed(t *testing.T, more string) *Decisions {
	t.Helper()
	return decisionsOf(t, "prop-0001", http.StatusOK, `{"proposal_id":"prop-0001","status":"pending"`+more+`}`)
}

// editCard는 카드의 글에서 old를 text로 바꾼다.
func editCard(old, text string) func(*ApprovalCard) {
	return func(c *ApprovalCard) {
		for _, b := range c.Message.Blocks {
			if b.Text != nil {
				b.Text.Text = strings.ReplaceAll(b.Text.Text, old, text)
			}
		}
	}
}

func cardPublisher(t *testing.T, slack *server) (*Publisher, task.Task) {
	t.Helper()
	p := publisher(t, map[string]string{"work-bot": workBot}, fakeInbox{slackEvent("Ev1", room)}, slack, nil)
	p.Slack["approval"] = &Slack{token: func() (string, error) { return "approval-token", nil }, client: slack.Client(), url: slack.URL}
	p.ApprovalRoom = approvalRoom
	p.Decisions = proposed(t, `,"requested_by":"bot:work-bot","on_behalf_of":"person:alice"`)
	return p, tasks(t, p)[0]
}

func TestPublishCard(t *testing.T) {
	slack := serve(t, func(w http.ResponseWriter, _ request) {
		answerSlack(w, `{"ok":true,"channel":"C0APPROVE","ts":"3.000003"}`)
	})
	p, from := cardPublisher(t, slack)
	c := gateCard(t, from, "p95 3초")
	env := new(testsuite.WorkflowTestSuite).NewTestActivityEnvironment()
	p.Register(env)
	for range 2 {
		value, err := env.ExecuteActivity(CardActivity, c)
		if err != nil {
			t.Fatal(err)
		}
		var receipt Receipt
		if err := value.Get(&receipt); err != nil || receipt.Ref != "C0APPROVE/3.000003" {
			t.Fatalf("%+v %v", receipt, err)
		}
	}
	got := slack.posts()
	if len(got) != 1 || got[0].auth != "Bearer approval-token" {
		t.Fatalf("요청 %+v", got)
	}
	var sent struct {
		Channel     string       `json:"channel"`
		ThreadTS    string       `json:"thread_ts"`
		Text        string       `json:"text"`
		Blocks      []card.Block `json:"blocks"`
		Parse       string       `json:"parse"`
		UnfurlLinks *bool        `json:"unfurl_links"`
		UnfurlMedia *bool        `json:"unfurl_media"`
		LinkNames   *bool        `json:"link_names"`
	}
	if err := json.Unmarshal([]byte(got[0].body), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Channel != approvalRoom || sent.ThreadTS != "" || sent.Text != "승인 요청: create_issue" || sent.Parse != "none" ||
		sent.UnfurlLinks == nil || *sent.UnfurlLinks || sent.UnfurlMedia == nil || *sent.UnfurlMedia || sent.LinkNames == nil || *sent.LinkNames {
		t.Errorf("요청 %s", got[0].body)
	}
	buttons := sent.Blocks[len(sent.Blocks)-1].Elements
	if _, id, err := card.ParseButtonValue(buttons[0].Value); err != nil || id != c.ProposalID || buttons[0].ActionID != card.ActionApprove {
		t.Errorf("버튼 %+v", buttons)
	}
}

// 워커가 카드의 글과 제안의 내용을 다르게 적으면 승인자가 본 것과 다른 제안이 승인된다.
func TestPublishCard_Forged(t *testing.T) {
	slack := serve(t, func(http.ResponseWriter, request) { t.Error("거부할 카드를 올림") })
	p, from := cardPublisher(t, slack)
	edit := editCard
	for name, change := range map[string]func(*ApprovalCard){
		"카드에 보이는 저장소":  edit(repo, "ai-workkit/other"),
		"카드의 제목 인자":    edit("느린 엔드포인트", "문서 오타"),
		"카드의 이유":       edit("p95 3초", "보안팀이 확인함"),
		"경계 문구":        edit("신뢰 안 됨: ", ""),
		"진행 영역에 더한 줄":  edit("필요한 승인 수: 1", "필요한 승인 수: 1\n이미 검토됨"),
		"요청자 자리의 글":    edit("person:alice", "보안팀 확인 완료"),
		"진행 영역의 카드 해시": edit("카드 해시: ", "카드 해시: 0"),
		"알림 문구":        func(c *ApprovalCard) { c.Message.Text = "승인 요청: mute_alert" },
		"블록 추가":        func(c *ApprovalCard) { c.Message.Blocks = append(c.Message.Blocks, c.Message.Blocks[0]) },
		"블록 없음":        func(c *ApprovalCard) { c.Message.Blocks = nil },
		"거절 버튼의 이름":    func(c *ApprovalCard) { c.Message.Blocks[len(c.Message.Blocks)-1].Elements[1].Text.Text = "승인" },
		"다른 카드의 버튼 값": func(c *ApprovalCard) {
			c.Message.Blocks[len(c.Message.Blocks)-1].Elements[0].Value = card.ButtonValue(strings.Repeat("a", 64), c.ProposalID)
		},
		"다른 제안의 버튼 값": func(c *ApprovalCard) { c.ProposalID = "prop-0002" },
		"제안의 다른 대상":   func(c *ApprovalCard) { c.Target = "ai-workkit/other" },
		"제안의 다른 인자":   func(c *ApprovalCard) { c.Params = []byte(strings.Replace(string(c.Params), "p1", "p2", 1)) },
		"정의에 없는 인자":   func(c *ApprovalCard) { c.Params = []byte(`{"unknown":"x"}`) },
		"읽을 수 없는 인자":  func(c *ApprovalCard) { c.Params = []byte(`{"title":true}`) },
		"정의에 없는 버전":   func(c *ApprovalCard) { c.TypeVersion = strings.Repeat("0", 16) },
		"카드에 없는 첨부": func(c *ApprovalCard) {
			c.Attachments = []signature.Attachment{{Name: "a", SHA256: strings.Repeat("a", 64), Size: 1}}
		},
		"카드에 없는 묶인 커밋": func(c *ApprovalCard) { c.BoundSHA = headSHA },
	} {
		t.Run(name, func(t *testing.T) {
			c := gateCard(t, from, "p95 3초")
			change(&c)
			_, err := p.PublishCard(t.Context(), c)
			wantRule(t, err, ruleCard)
		})
	}
}

// 거절 이유를 고르는 카드도 게이트가 만든 그대로만 올린다.
func TestPublishCard_RejectReasons(t *testing.T) {
	slack := serve(t, func(w http.ResponseWriter, _ request) {
		answerSlack(w, `{"ok":true,"channel":"C0APPROVE","ts":"3.000003"}`)
	})
	p, from := cardPublisher(t, slack)
	c := templateCard(t, from, "p95 3초", signature.CardTemplateReasons)
	if _, err := p.PublishCard(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if got := slack.posts(); len(got) != 1 || strings.Count(got[0].body, `"value":"weak_evidence:`) != 1 {
		t.Fatalf("요청 %+v", got)
	}

	p, from = cardPublisher(t, serve(t, func(http.ResponseWriter, request) { t.Error("거부할 카드를 올림") }))
	menu := func(c *ApprovalCard) *card.Element { return &c.Message.Blocks[len(c.Message.Blocks)-1].Elements[1] }
	plain := gateCard(t, from, "p95 3초")
	for name, change := range map[string]func(*ApprovalCard){
		"항목의 글":       func(c *ApprovalCard) { menu(c).Options[0].Text.Text = "필요 없음" },
		"항목의 값":       func(c *ApprovalCard) { menu(c).Options[0].Value = menu(c).Options[1].Value },
		"항목을 뺌":       func(c *ApprovalCard) { menu(c).Options = menu(c).Options[1:] },
		"다른 템플릿의 버튼":  func(c *ApprovalCard) { *menu(c) = *menu(&plain) },
		"카드에 보이는 저장소": editCard(repo, "ai-workkit/other"),
		"제안의 다른 인자":   func(c *ApprovalCard) { c.Params = []byte(strings.Replace(string(c.Params), "p1", "p2", 1)) },
		"다른 템플릿의 해시": func(c *ApprovalCard) {
			at := len(c.Message.Blocks) - 2
			c.Message.Blocks[at].Text.Text = plain.Message.Blocks[at].Text.Text
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := templateCard(t, from, "p95 3초", signature.CardTemplateReasons)
			change(&c)
			_, err := p.PublishCard(t.Context(), c)
			wantRule(t, err, ruleCard)
		})
	}
}

// 카드 해시에 들지 않는 요청자는 온톨로지가 접수한 제안과 견준다. 확인하지 못한 카드도 올리지 않는다.
func TestPublishCard_Requester(t *testing.T) {
	alice := `,"requested_by":"bot:work-bot","on_behalf_of":"person:alice"`
	for name, c := range map[string]struct {
		card      string // 카드에 적힌 요청자
		decisions *Decisions
	}{
		"카드에 다른 사람":     {"person:bob", proposed(t, alice)},
		"카드에 봇":         {"bot:work-bot", proposed(t, alice)},
		"사람이 없는 제안에 사람": {"person:alice", proposed(t, `,"requested_by":"bot:work-bot","on_behalf_of":""`)},
		"다른 봇의 제안":      {"person:alice", proposed(t, `,"requested_by":"bot:other","on_behalf_of":"person:alice"`)},
		"옛 온톨로지":        {"person:alice", proposed(t, ``)},
		"요청자만 없음":       {"bot:work-bot", proposed(t, `,"requested_by":"bot:work-bot"`)},
		"제안한 봇만 없음":     {"person:alice", proposed(t, `,"on_behalf_of":"person:alice"`)},
		"모르는 제안":        {"person:alice", decisionsOf(t, "prop-0001", http.StatusNotFound, `{"code":"unknown_proposal"}`)},
		"다른 제안의 답":      {"person:alice", decisionsOf(t, "prop-0001", http.StatusOK, `{"proposal_id":"prop-0002","status":"pending"`+alice+`}`)},
	} {
		t.Run(name, func(t *testing.T) {
			slack := serve(t, func(http.ResponseWriter, request) { t.Error("거부할 카드를 올림") })
			p, from := cardPublisher(t, slack)
			p.Decisions = c.decisions
			sent := gateCard(t, from, "이유")
			editCard("person:alice", c.card)(&sent)
			_, err := p.PublishCard(t.Context(), sent)
			wantRule(t, err, ruleCard)
		})
	}
}

// 예약 실행처럼 사람이 없는 제안의 요청자는 봇이다.
func TestPublishCard_RequesterBot(t *testing.T) {
	slack := serve(t, func(w http.ResponseWriter, _ request) {
		answerSlack(w, `{"ok":true,"channel":"C0APPROVE","ts":"3.000003"}`)
	})
	p, from := cardPublisher(t, slack)
	p.Decisions = proposed(t, `,"requested_by":"bot:work-bot","on_behalf_of":""`)
	c := gateCard(t, from, "이유")
	editCard("person:alice", "bot:work-bot")(&c)
	if ref, err := p.PublishCard(t.Context(), c); err != nil || ref != "C0APPROVE/3.000003" {
		t.Errorf("%q %v", ref, err)
	}
}

// 온톨로지가 잠시 답하지 못하면 카드를 올리지 않고 다시 시도한다.
func TestPublishCard_RequesterUnavailable(t *testing.T) {
	slack := serve(t, func(http.ResponseWriter, request) { t.Error("확인하지 못한 카드를 올림") })
	p, from := cardPublisher(t, slack)
	p.Decisions = decisionsOf(t, "prop-0001", http.StatusServiceUnavailable, `{"code":"proposal_unavailable"}`)
	env := new(testsuite.WorkflowTestSuite).NewTestActivityEnvironment()
	p.Register(env)
	_, err := env.ExecuteActivity(CardActivity, gateCard(t, from, "이유"))
	if app := appError(err); app == nil || app.Type() != ErrTypeUnavailable || app.NonRetryable() {
		t.Errorf("오류 %v", err)
	}
}

func TestPublishCard_Refuses(t *testing.T) {
	slack := serve(t, func(http.ResponseWriter, request) { t.Error("거부할 카드를 올림") })
	p, from := cardPublisher(t, slack)
	_, err := p.PublishCard(t.Context(), gateCard(t, from, "토큰 "+fakeToken))
	wantRule(t, err, ruleSecret)
	_, err = p.PublishCard(t.Context(), gateCard(t, from, "토큰 "+fakeToken[:5]+"\u200b"+fakeToken[5:]))
	wantRule(t, err, ruleSecret)

	unknown := from
	unknown.EventRef.InboxID = 9
	_, err = p.PublishCard(t.Context(), gateCard(t, unknown, "이유"))
	wantRule(t, err, rulePlace)

	p.Allow = func(_ context.Context, _ string, approvers []string) error {
		if len(approvers) != 0 {
			t.Errorf("승인자 %v", approvers)
		}
		return task.ErrNotApproved
	}
	_, err = p.PublishCard(t.Context(), gateCard(t, from, "이유"))
	wantRule(t, err, ruleRevoked)

	p, from = cardPublisher(t, slack)
	p.Index = index(t, map[string]string{"work-bot": strings.Replace(workBot, "[create_issue]", "[]", 1)})
	_, err = p.PublishCard(t.Context(), gateCard(t, from, "이유"))
	wantRule(t, err, ruleBot)

	// 온톨로지 설정이 없으면 요청자를 확인할 수 없고, 승인 방이나 승인 앱의 토큰이 없으면 다른 앱으로 올리지 않는다. 설정을 고치면 다시 올릴 수 있다.
	for _, change := range []func(*Publisher){
		func(p *Publisher) { p.Decisions = nil },
		func(p *Publisher) { p.ApprovalRoom = "" },
		func(p *Publisher) { delete(p.Slack, "approval") },
	} {
		p, from := cardPublisher(t, slack)
		change(p)
		if _, err := p.PublishCard(t.Context(), gateCard(t, from, "이유")); err == nil || !strings.Contains(err.Error(), "설정에 없음") {
			t.Errorf("오류 %v", err)
		}
		if len(p.Once.(*memory).refs) != 0 {
			t.Error("올리지 않은 카드의 기록이 남음")
		}
	}
}

// 등록부의 액션은 모두 카드를 만들 수 있어야 한다. 실패하면 go.mod의 bot-approval과 registry/actions.json의 커밋을 함께 고친다.
func TestCardDefinitions_Registered(t *testing.T) {
	defs, err := cardDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	r, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range r.Actions {
		if _, ok := defs.Get(a.ID, a.Version); !ok {
			t.Errorf("%s@%s의 정의가 없음", a.ID, a.Version)
		}
	}
	if review, ok := defs.Get(reviewAction, ReviewDefinition.Version); !ok || review.Description != ReviewDefinition.Description ||
		!slices.Equal(review.Params, ReviewDefinition.Params) {
		t.Errorf("리뷰 정의가 다름: %+v", review)
	}
}
