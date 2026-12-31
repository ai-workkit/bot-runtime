package publish

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/bot-approval/signature"

	"github.com/ai-workkit/bot-runtime/publish/document"
)

// fakeDocuments는 관문이 채운 표다. 부탁받은 id를 센다.
type fakeDocuments struct {
	answers   map[string]document.Answer
	requested []string
	err       error
}

func (f *fakeDocuments) Request(_ context.Context, id string) error {
	f.requested = append(f.requested, id)
	return f.err
}

func (f *fakeDocuments) Read(_ context.Context, id string) (document.Answer, error) {
	a, ok := f.answers[id]
	switch {
	case f.err != nil:
		return document.Answer{}, f.err
	case !ok:
		return document.Answer{}, document.ErrNotReady
	}
	return a, nil
}

// 제안 id로 부르면 관문이 채운 문서를 검증해 한 번만 올린다. 표의 문서를 그대로 믿지 않는다.
func TestPublishApproved_FromDocuments(t *testing.T) {
	good := approved(t).Envelope
	doc, _ := split(t, good)
	other := signed(t, func(doc *signature.Payload, _ map[string]string) { doc.ProposalID = "p-other" })
	for name, c := range map[string]struct {
		answers map[string]document.Answer
		change  func(a *Approved)
		ok      bool
	}{
		"문서가 있음":        {map[string]document.Answer{doc.ProposalID: {Envelope: good}}, nil, true},
		"문서가 없음":        {nil, nil, false},
		"문서가 나오지 않음":    {map[string]document.Answer{doc.ProposalID: {Code: "expired"}}, nil, false},
		"다른 제안의 문서":     {map[string]document.Answer{doc.ProposalID: {Envelope: other}}, nil, false},
		"서명이 틀린 문서":     {map[string]document.Answer{doc.ProposalID: {Envelope: []byte(strings.Replace(string(good), `"sig":"`, `"sig":"A`, 1))}}, nil, false},
		"워커가 넘긴 문서도 있음": {map[string]document.Answer{doc.ProposalID: {Envelope: good}}, func(a *Approved) { a.Envelope = good }, false},
		"첨부가 승인 문서와 다름": {map[string]document.Answer{doc.ProposalID: {Envelope: good}}, func(a *Approved) { a.Attachments["comments.json"] = []byte("[ ]") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := reviewServer(t)
			p := reviewPublisher(t, s)
			p.Documents = &fakeDocuments{answers: c.answers}
			a := approved(t)
			a.Envelope, a.ProposalID = nil, doc.ProposalID
			if c.change != nil {
				c.change(&a)
			}
			for range 2 { // 다시 불러도 리뷰는 하나다
				id, err := p.PublishApproved(t.Context(), a)
				if c.ok != (err == nil) || c.ok && id != "900" {
					t.Errorf("%q %v", id, err)
				}
				if _, rejected := errors.AsType[*RejectError](err); !c.ok && !rejected {
					t.Errorf("다시 시도할 오류: %v", err)
				}
			}
			if n := len(s.posts()); n != map[bool]int{true: 1, false: 0}[c.ok] {
				t.Errorf("리뷰 %d개", n)
			}
		})
	}
	p := reviewPublisher(t, reviewServer(t))
	if _, err := p.PublishApproved(t.Context(), Approved{BotID: "review-bot", ProposalID: "p-1"}); err == nil || !strings.Contains(err.Error(), "읽을 곳이 없음") {
		t.Errorf("읽을 곳이 없는 게시기: %v", err)
	}
	p.Documents = &fakeDocuments{err: errors.New("DB")}
	_, err := p.PublishApproved(t.Context(), Approved{BotID: "review-bot", ProposalID: "p-1"})
	if _, rejected := errors.AsType[*RejectError](err); err == nil || rejected {
		t.Errorf("DB 오류를 거부로 봄: %v", err)
	}
}

// 승인된 뒤에만 문서를 부탁하고, 문서가 올 때까지 다시 읽는다.
func TestDecisions_Document(t *testing.T) {
	open := Waiting{ProposalID: "p-1", ExpiresAt: time.Now().Add(time.Hour), Document: true}
	over := open
	over.ExpiresAt = time.Now().Add(-time.Hour)
	guard := open
	guard.Document = false
	stopped := open
	stopped.BotID = "stopped"
	ready := map[string]document.Answer{"p-1": {Envelope: []byte("{}")}}
	for name, c := range map[string]struct {
		status    string
		w         Waiting
		documents fakeDocuments
		want      Decision
		kind      string
		retry     bool
		requested int
	}{
		"승인 전":         {StatusPending, open, fakeDocuments{answers: ready}, Decision{}, ErrTypeUndecided, true, 0},
		"승인됨":          {StatusApproved, open, fakeDocuments{}, Decision{}, ErrTypeUndecided, true, 1},
		"문서가 옴":        {StatusApproved, open, fakeDocuments{answers: ready}, Decision{Status: StatusApproved, Document: true}, "", false, 0},
		"문서가 나오지 않음":   {StatusApproved, open, fakeDocuments{answers: map[string]document.Answer{"p-1": {Code: "no_envelope"}}}, Decision{}, ErrTypeNoDocument, false, 0},
		"DB 오류":        {StatusApproved, open, fakeDocuments{err: errors.New("DB")}, Decision{}, ErrTypeStatus, true, 0},
		"기한이 지남":       {StatusApproved, over, fakeDocuments{answers: ready}, Decision{Status: StatusApproved}, "", false, 0},
		"차단된 봇":        {StatusApproved, stopped, fakeDocuments{answers: ready}, Decision{}, "bot_blocked", false, 0},
		"이미 실행됨":       {StatusExecuted, open, fakeDocuments{answers: ready}, Decision{Status: StatusExecuted}, "", false, 0},
		"실행기가 게시기가 아님": {StatusApproved, guard, fakeDocuments{answers: ready}, Decision{}, ErrTypeUndecided, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			p := &Publisher{Decisions: decisions(t, 200, `{"proposal_id":"p-1","status":"`+c.status+`"}`), Documents: &c.documents,
				Blocked: func(_ context.Context, botID string) bool { return botID == "stopped" }}
			got, err := p.decide(t.Context(), c.w)
			if len(c.documents.requested) != c.requested {
				t.Errorf("%d번 부탁함", len(c.documents.requested))
			}
			if c.kind == "" {
				if err != nil || got != c.want {
					t.Errorf("%+v, %v", got, err)
				}
				return
			}
			if app := appError(err); app == nil || app.Type() != c.kind || app.NonRetryable() == c.retry {
				t.Errorf("%+v, %v", got, err)
			}
		})
	}
}
