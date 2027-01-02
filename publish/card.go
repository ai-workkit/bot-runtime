package publish

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ai-workkit/bot-approval/card"
	actiondefs "github.com/ai-workkit/bot-approval/defs"
	"github.com/ai-workkit/bot-approval/signature"
	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-runtime/task"
)

// approvalApp은 승인 카드를 올리는 앱이다. 게이트는 다른 앱의 버튼을 거부한다.
const approvalApp = "approval"

// actionDefinition은 카드에 쓰는 액션 정의의 값이다.
type actionDefinition struct {
	signature.ActionDef
	target string // 대상을 적은 파라미터의 이름
	policy bool   // 필요한 승인이 0건이라 정책이 승인함
}

// actionDefinitions는 승인 게이트가 카드를 만드는 것과 같은 액션 정의다. 한 액션의 버전이 둘일 수 있다.
var actionDefinitions = sync.OnceValues(func() ([]actionDefinition, error) {
	var files []struct {
		ID          string               `json:"id"`
		Version     string               `json:"version"`
		Description string               `json:"description"`
		Risk        string               `json:"risk"`
		Parameters  []signature.ParamDef `json:"parameters"`
		Target      struct {
			Param string `json:"param"`
		} `json:"target"`
		Submission struct {
			Approvals int `json:"approvals"`
		} `json:"submission"`
		Revert struct {
			Kind   string `json:"kind"`
			Action string `json:"action"`
		} `json:"revert"`
	}
	if err := json.Unmarshal(actiondefs.ActionsJSON, &files, json.MatchCaseInsensitiveNames(true)); err != nil {
		return nil, fmt.Errorf("publish: 액션 정의: %w", err)
	}
	defs := make([]actionDefinition, len(files))
	for i, f := range files {
		defs[i] = actionDefinition{signature.ActionDef{
			Action: f.ID, Version: f.Version, Description: f.Description, Risk: f.Risk,
			RevertKind: f.Revert.Kind, RevertAction: f.Revert.Action, Params: f.Parameters,
		}, f.Target.Param, f.Submission.Approvals == 0}
	}
	return defs, nil
})

var cardDefinitions = sync.OnceValues(func() (signature.ActionDefs, error) {
	files, err := actionDefinitions()
	if err != nil {
		return signature.ActionDefs{}, err
	}
	defs := make([]signature.ActionDef, len(files))
	for i, f := range files {
		defs[i] = f.ActionDef
	}
	return signature.NewActionDefs(defs...)
})

// ApprovalCard는 승인 게이트에 접수된 제안 하나의 카드 게시 요청이다.
type ApprovalCard struct {
	Task        task.Task              `json:"task"` // 제안을 낸 실행
	ProposalID  string                 `json:"proposal_id"`
	ActionType  string                 `json:"action_type"`
	TypeVersion string                 `json:"action_type_version"`
	Target      string                 `json:"target"`
	BoundSHA    string                 `json:"bound_sha"`
	Reason      string                 `json:"reason"`
	Params      jsontext.Value         `json:"params"`
	Attachments []signature.Attachment `json:"attachments"`
	Message     card.Message           `json:"message"` // 접수 응답의 message 그대로
}

// PolicyActions는 사람 승인 없이 실행되는 액션이다.
func PolicyActions() (map[string]bool, error) {
	defs, err := actionDefinitions()
	if err != nil {
		return nil, err
	}
	actions := map[string]bool{}
	for _, def := range defs {
		if def.policy {
			actions[def.Action] = true
		}
	}
	return actions, nil
}

// Identify는 카드의 해시가 cardSHA256인 정의에서 TypeVersion과 Target을 채운다. 접수 응답에는 이 둘이 없다.
// 접수된 카드가 보낸 제안의 내용과 다르면 맞는 정의가 없어 오류다.
func (c ApprovalCard) Identify(cardSHA256 string) (ApprovalCard, error) {
	defs, err := actionDefinitions()
	if err != nil {
		return ApprovalCard{}, err
	}
	var params signature.Params
	if err := json.Unmarshal(c.Params, &params); err != nil {
		return ApprovalCard{}, errors.New("publish: 제안의 params를 읽을 수 없음") // err에는 값이 들어 있을 수 있다
	}
	for _, def := range defs {
		at := slices.IndexFunc(params, func(p signature.Param) bool { return p.Name() == def.target })
		if def.Action != c.ActionType || at < 0 {
			continue
		}
		target, _ := params[at].StringValue()
		content, err := signature.NewCard(def.ActionDef, signature.CardInput{
			Target: target, BoundSHA: c.BoundSHA, Reason: c.Reason, Params: params, Attachments: c.Attachments,
		})
		if err != nil {
			continue // 다른 버전의 파라미터일 수 있다
		}
		if _, ok := content.Shown(cardSHA256); ok {
			c.TypeVersion, c.Target = def.Version, target
			return c, nil
		}
	}
	return ApprovalCard{}, errors.New("publish: 접수된 카드의 해시가 보낸 제안과 다름")
}

// PublishCard는 승인 카드를 승인 방에 한 번 올린다. 카드가 제안의 내용이나 요청자와 다르면 올리지 않는다.
func (p *Publisher) PublishCard(ctx context.Context, c ApprovalCard) (string, error) {
	if _, err := p.origin(ctx, c.Task); err != nil {
		return "", err
	}
	if !slices.Contains(p.Index.Bot(c.Task.BotID).Actions, c.ActionType) {
		return "", reject(ruleBot, "봇 %s의 켜진 정의에 제안한 액션이 없음", c.Task.BotID)
	}
	if err := c.check(); err != nil {
		return "", err
	}
	if err := p.allow(ctx, c.Task.BotID, nil); err != nil {
		return "", err
	}
	if err := p.requester(ctx, c); err != nil {
		return "", err
	}
	return p.once(ctx, claim{key: "card:" + c.ProposalID, botID: c.Task.BotID}, func(ctx context.Context) (string, error) {
		app := p.Slack[approvalApp]
		if app == nil || p.ApprovalRoom == "" {
			return "", &sendError{err: errors.New("publish: 승인 방이나 승인 앱의 토큰이 설정에 없음")}
		}
		return app.send(ctx, slackMessage{Channel: p.ApprovalRoom, Text: c.Message.Text, Blocks: c.Message.Blocks, Parse: "none"})
	})
}

var (
	// 카드 해시에 들지 않아 제안의 내용으로 다시 만들 수 없는 값이다. 게이트가 접수할 때 정한다.
	progressRE = regexp.MustCompile(`^요청자: ((?:person|bot):[^\s\\]{1,256})\n필요한 승인 수: ([1-9][0-9]?)\n기한: (\S+)\n카드 해시: ([0-9a-f]{64})$`)
	hiddenRE   = regexp.MustCompile(`\\u\{[0-9a-f]+\}`) // 카드가 보이지 않는 글자를 적는 방법
)

// check는 제안의 내용으로 카드를 다시 만들어 Message와 같은지 본다. 워커가 글을 고쳐 다른 제안의 승인을 받지 못하게 한다.
func (c ApprovalCard) check() error {
	defs, err := cardDefinitions()
	if err != nil {
		return err
	}
	def, ok := defs.Get(c.ActionType, c.TypeVersion)
	if !ok {
		return reject(ruleCard, "액션 정의에 없는 액션이나 버전")
	}
	var params signature.Params
	if err := json.Unmarshal(c.Params, &params); err != nil {
		return reject(ruleCard, "params를 읽을 수 없음")
	}
	content, err := signature.NewCard(def, signature.CardInput{
		Target: c.Target, BoundSHA: c.BoundSHA, Reason: c.Reason, Params: params, Attachments: c.Attachments,
	})
	if err != nil {
		return reject(ruleCard, "params가 액션 정의와 맞지 않음")
	}
	view, sum, ok := c.view()
	if !ok {
		return reject(ruleCard, "진행 영역의 형식이 다름")
	}
	content, ok = content.Shown(sum) // 게이트가 고른 템플릿
	if !ok {
		return reject(ruleCard, "카드가 제안의 내용과 다름")
	}
	want, err := card.New(content, view)
	if err != nil || !reflect.DeepEqual(c.Message, want) {
		return reject(ruleCard, "카드가 제안의 내용과 다름")
	}
	for _, b := range c.Message.Blocks {
		if b.Text == nil {
			continue
		}
		if err := leaks(hiddenRE.ReplaceAllString(b.Text.Text, "")); err != nil {
			return err
		}
	}
	return nil
}

// requester는 카드에 적힌 요청자가 온톨로지가 접수한 제안의 것인지 본다. 카드 해시에 들지 않아 check로는 알 수 없고,
// 작업의 요청자는 slack:<팀>/<사용자>라 person:<id>와 바로 견줄 수 없다.
func (p *Publisher) requester(ctx context.Context, c ApprovalCard) error {
	if p.Decisions == nil {
		return &sendError{err: errors.New("publish: 카드의 요청자를 확인할 온톨로지가 설정에 없음")}
	}
	got, err := p.Decisions.status(ctx, c.ProposalID)
	if app, ok := errors.AsType[*temporal.ApplicationError](err); ok && app.NonRetryable() {
		return reject(ruleCard, "제안의 요청자를 읽을 수 없음: %s", app.Message())
	}
	if err != nil {
		return err
	}
	if got.RequestedBy == nil || got.OnBehalfOf == nil {
		return reject(ruleCard, "온톨로지가 제안의 요청자를 주지 않음")
	}
	want := *got.OnBehalfOf
	if want == "" {
		want = *got.RequestedBy
	}
	if view, _, ok := c.view(); !ok || view.RequestedBy != want || *got.RequestedBy != "bot:"+c.Task.BotID {
		return reject(ruleCard, "카드의 요청자나 제안한 봇이 접수된 제안과 다름")
	}
	return nil
}

// view는 카드의 진행 영역과 거기 적힌 카드 해시를 읽는다. 버튼 바로 앞의 블록이다.
func (c ApprovalCard) view() (card.View, string, bool) {
	at := len(c.Message.Blocks) - 2
	if at < 0 || c.Message.Blocks[at].Text == nil {
		return card.View{}, "", false
	}
	m := progressRE.FindStringSubmatch(c.Message.Blocks[at].Text.Text)
	if m == nil {
		return card.View{}, "", false
	}
	required, err := strconv.Atoi(m[2])
	if err != nil {
		return card.View{}, "", false
	}
	expires, err := time.Parse(time.RFC3339, m[3])
	return card.View{ProposalID: c.ProposalID, RequestedBy: m[1], Required: required, ExpiresAt: expires}, m[4], err == nil
}
