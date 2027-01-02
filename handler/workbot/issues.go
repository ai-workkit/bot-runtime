package workbot

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-workkit/work-bot/card"
	"go.temporal.io/sdk/activity"

	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
	"github.com/ai-workkit/bot-runtime/worker/declarative/guardproxy"
)

// boardIssues는 registry/tools.yaml의 도구 이름이다. 팀이 소유한 저장소의 끝나지 않은 이슈를 모두 돌려준다.
const boardIssues = "board_issues"

// Toolbox는 읽기 전용 도구 프록시다. *guardproxy.Client가 구현한다.
type Toolbox interface {
	Call(ctx context.Context, name string, args jsontext.Value) (text string, failed bool, err error)
}

// StoredQueries는 Config.Queries를 만든다. open은 (*declarative.Queries).Open이라 선언형 봇과 같은 길로 토큰을 받고 프록시를 띄운다.
func StoredQueries(open func(ctx context.Context, t task.Task, tools []string) (*guardproxy.Client, func() error, error)) func(context.Context, task.Task) (Toolbox, func() error, error) {
	return func(ctx context.Context, t task.Task) (Toolbox, func() error, error) {
		return open(ctx, t, []string{boardIssues})
	}
}

// issues는 실행 한 번의 이슈 조회다. bot.Lookup을 구현한다.
type issues struct {
	c       Config
	task    task.Task
	origins []string // 부른 도구
}

type issue struct {
	ID         string    `json:"id"`
	ObservedAt time.Time `json:"observed_at"`
	Stale      bool      `json:"stale"`
	Properties struct {
		Key      string   `json:"key"` // 소유자/저장소#번호
		Title    string   `json:"title"`
		Status   string   `json:"status"`
		Assignee string   `json:"assignee"` // Person의 id. 답에 적지 않는다
		Labels   []string `json:"labels"`
		URL      string   `json:"url"`
	} `json:"properties"`
}

// Look은 번호로 이슈 하나를 찾는 저장된 질의가 없어 팀의 목록에서 고른다.
func (l *issues) Look(ctx context.Context, args map[string]string) (card.Draft, error) {
	key := args["repo"] + "#" + args["number"]
	list, err := l.list(ctx)
	if err != nil {
		return card.Draft{}, err
	}
	for _, i := range list {
		if strings.EqualFold(i.Properties.Key, key) {
			return i.draft(), nil
		}
	}
	return card.Draft{Unverified: []string{
		key + "의 상태. " + l.c.Team + " 팀의 끝나지 않은 이슈에 없음. 닫혔거나, PR이거나, 다른 팀의 저장소이거나, 볼 수 없는 이슈일 수 있음",
	}}, nil
}

func (l *issues) list(ctx context.Context) ([]issue, error) {
	args, err := json.Marshal(map[string]string{"team": l.c.Team})
	if err != nil {
		return nil, err
	}
	tools, stop, err := l.c.Queries(ctx, l.task)
	if err != nil {
		return nil, fmt.Errorf("온톨로지 질의를 열지 못함: %w", err)
	}
	defer func() {
		if err := stop(); err != nil && activity.IsActivity(ctx) { // 토큰 파일이 남았을 수 있다. 읽은 결과는 버리지 않는다
			activity.GetLogger(ctx).Error("질의 프록시를 정리하지 못함", "task_id", l.task.TaskID, "error", err)
		}
	}()
	l.origins = []string{task.ToolOrigin(boardIssues)}
	start := time.Now()
	text, failed, err := tools.Call(ctx, boardIssues, args)
	runrecord.Tool(ctx, start, boardIssues, failed || err != nil)
	switch {
	case err != nil:
		return nil, err
	case failed: // text는 실패의 종류이고 상류의 글이 아니다
		return nil, fmt.Errorf("%s: %s", boardIssues, text)
	}
	var answer struct {
		Objects []issue `json:"objects"`
		Next    *string `json:"next"`
	}
	// 잘린 응답은 JSON이 아니다. 해석 오류에는 이슈의 값이 들어갈 수 있어 붙이지 않는다
	if err := json.Unmarshal([]byte(text), &answer); err != nil || answer.Objects == nil || answer.Next == nil || *answer.Next != "" {
		return nil, errors.New(boardIssues + ": 목록 전체를 읽지 못함")
	}
	return answer.Objects, nil
}

func (i issue) draft() card.Draft {
	p := i.Properties
	state := fmt.Sprintf("「%s」의 상태는 %s. %s에 수집", p.Title, p.Status, i.ObservedAt.UTC().Format("2006-01-02 15:04 UTC"))
	claims := []string{state}
	if len(p.Labels) > 0 {
		claims = append(claims, "라벨: "+strings.Join(p.Labels, ", "))
	}
	d := card.Draft{Evidence: []card.Evidence{{ID: i.ID, Label: p.Key, URL: p.URL}}}
	if p.Assignee != "" {
		claims = append(claims, "담당자가 있음")
	} else { // 계정이 Person과 이어지지 않아도 빈 값이다
		d.Unverified = append(d.Unverified, "담당자. 없거나 온톨로지의 사람과 이어지지 않음")
	}
	if i.Stale {
		d.Unverified = append(d.Unverified, "지금도 같은지. 출처와 맞춘 지 오래된 값임")
	}
	for _, text := range claims {
		d.Verified = append(d.Verified, card.Claim{Text: text, EvidenceIDs: []string{i.ID}})
	}
	return d
}
