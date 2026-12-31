package publish

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.temporal.io/sdk/activity"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/task"
)

// 측정값이 아닌 설계 값이다. audienceTimeout은 활동의 3분 안에 개인 메시지와 방의 한 줄까지 보낼 시간을 남긴다.
const (
	audienceTimeout = 45 * time.Second
	roomTimeout     = 5 * time.Second // 온톨로지는 3초 안에 판단한다
	maxMembers      = 200
)

const sentPrivately = "개인 메시지로 보냄"

var (
	requesterRE = regexp.MustCompile(`^slack:[A-Z0-9]+/([UW][A-Z0-9]+)$`)
	directRE    = regexp.MustCompile(`^D[A-Z0-9]+$`)
)

// Rooms는 온톨로지의 방 게시 확인 API다.
// 계약: ontology docs/design/authz.md의 POST /v1/authz/room-check
type Rooms struct{ client *signedhttp.Client }

// NewRooms는 주소와 키를 확인한다.
func NewRooms(c signedhttp.Config) (*Rooms, error) {
	client, err := signedhttp.New(c, "bot-runtime", "v1/authz/room-check")
	if err != nil {
		return nil, fmt.Errorf("publish: 온톨로지의 %w", err)
	}
	return &Rooms{client}, nil
}

// allCanRead는 members가 모두 evidence를 볼 수 있다고 온톨로지가 답한 때만 nil이다.
func (r *Rooms) allCanRead(ctx context.Context, members, evidence []string) error {
	ctx, cancel := context.WithTimeout(ctx, roomTimeout)
	defer cancel()
	body, err := json.Marshal(struct {
		Members  []string `json:"members"`
		Evidence []string `json:"evidence"`
	}{members, evidence})
	if err != nil {
		return err
	}
	status, data, err := r.client.Post(ctx, body)
	if err != nil {
		return fmt.Errorf("온톨로지 호출: %w", err)
	}
	var answer struct {
		Audience string `json:"audience"`
	}
	if status != http.StatusOK {
		return fmt.Errorf("온톨로지 응답 HTTP %d", status)
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return fmt.Errorf("온톨로지 응답 읽기: %w", err)
	}
	if answer.Audience != "room" {
		return errors.New("근거를 볼 수 없는 구성원이 있음")
	}
	return nil
}

// answer는 답을 작업을 부른 자리나 요청자의 개인 메시지에 올린다.
func (p *Publisher) answer(ctx context.Context, t task.Task, o task.Output, body string) (string, error) {
	app := p.Slack[t.ReplyTo.App]
	if app == nil {
		return "", &sendError{err: fmt.Errorf("publish: Slack 앱 %s의 토큰이 설정에 없음", t.ReplyTo.App)}
	}
	private := p.audience(ctx, app, t, o)
	if private == nil {
		return app.post(ctx, *t.ReplyTo, body)
	}
	if activity.IsActivity(ctx) {
		activity.GetLogger(ctx).Warn("답을 방에 올리지 않음", "bot_id", t.BotID, "task_id", t.TaskID, "reason", private.Error())
	}
	requester := requesterRE.FindStringSubmatch(t.OnBehalfOf)
	if requester == nil {
		return "", reject(ruleAudience, "방의 모두가 근거를 볼 수 있다고 확인되지 않았고 개인 메시지로 보낼 요청자가 없음")
	}
	direct, err := app.direct(ctx, requester[1])
	if err != nil {
		return "", err
	}
	return app.post(ctx, task.Target{Channel: direct}, body)
}

// audience는 답을 방에 올려도 되면 nil이고, 아니면 이유를 돌려준다. 확인하지 못한 것도 이유다.
func (p *Publisher) audience(ctx context.Context, app *Slack, t task.Task, o task.Output) error {
	if t.EventRef.Type == "message.im" { // 봇과의 개인 메시지에는 요청자뿐이다
		return nil
	}
	if unlisted(p.Index.Bot(t.BotID), o) {
		return errors.New("도구가 돌려준 객체를 모두 알 수 없음")
	}
	if len(o.EvidenceRefs) == 0 {
		return nil
	}
	if p.Rooms == nil {
		return errors.New("온톨로지 설정이 없음")
	}
	ctx, cancel := context.WithTimeout(ctx, audienceTimeout)
	defer cancel()
	members, err := app.members(ctx, t.ReplyTo.Channel)
	if err != nil {
		return fmt.Errorf("방의 구성원: %w", err)
	}
	return p.Rooms.allCanRead(ctx, members, o.EvidenceRefs)
}

// unlisted는 도구를 썼을 수 있는데 도구가 돌려준 객체가 근거에 다 있는지 모르는 답이면 참이다.
// 다 모았다는 말은 도구 호출을 워커의 코드가 하는 종류에서만 받는다. 처리기와 외부 워커의 말은 받지 않는다.
func unlisted(def *botdef.Definition, o task.Output) bool {
	if o.EvidenceComplete && (def.Kind == "declarative" || def.Kind == "agent") {
		return false
	}
	// 실행하는 동안 정의가 바뀌었을 수 있어 출력의 출처도 본다
	return len(def.Tools) > 0 || slices.ContainsFunc(o.BodyOrigins, func(origin string) bool {
		return origin == task.OriginAgentSandbox || strings.HasPrefix(origin, task.ToolOrigin(""))
	})
}

// notifyRoom은 답이 개인 메시지로 갔으면 작업을 부른 자리에 한 줄을 남긴다. 앞 시도가 답만 보내고 멈췄어도 ref로 안다.
func (p *Publisher) notifyRoom(ctx context.Context, t task.Task, ref string) error {
	channel, _, _ := strings.Cut(ref, "/")
	if channel == t.ReplyTo.Channel || !directRE.MatchString(channel) {
		return nil
	}
	_, err := p.once(ctx, claim{key: "notice:" + t.TaskID, botID: t.BotID}, func(ctx context.Context) (string, error) {
		return p.Slack[t.ReplyTo.App].post(ctx, *t.ReplyTo, sentPrivately)
	})
	return err
}

// members는 봇을 뺀 방의 구성원 전부다. 하나라도 읽지 못하면 오류다.
func (s *Slack) members(ctx context.Context, channel string) ([]string, error) {
	var users []string
	for cursor := ""; ; {
		var page struct {
			slackAnswer
			Members  []string `json:"members"`
			Metadata struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := s.read(ctx, "conversations.members", url.Values{"channel": {channel}, "limit": {"200"}, "cursor": {cursor}}, &page, &page.slackAnswer); err != nil {
			return nil, err
		}
		users = append(users, page.Members...)
		if len(users) > maxMembers {
			return nil, fmt.Errorf("구성원이 %d명을 넘음", maxMembers)
		}
		if cursor = page.Metadata.NextCursor; cursor == "" {
			break
		}
	}
	members := []string{}
	for _, user := range users {
		member, err := s.member(ctx, user)
		if err != nil {
			return nil, err
		}
		if member != "" {
			members = append(members, member)
		}
	}
	return members, nil
}

// member는 사용자를 온톨로지가 아는 이름으로 바꾼다. 다른 워크스페이스에서 초대한 사람은 그 사람의 팀이 된다. 봇이면 빈 글자다.
func (s *Slack) member(ctx context.Context, user string) (string, error) {
	if known, ok := s.people.Load(user); ok {
		return known.(string), nil
	}
	var answer struct {
		slackAnswer
		User struct {
			ID    string `json:"id"`
			Team  string `json:"team_id"`
			IsBot bool   `json:"is_bot"`
		} `json:"user"`
	}
	if err := s.read(ctx, "users.info", url.Values{"user": {user}}, &answer, &answer.slackAnswer); err != nil {
		return "", err
	}
	if answer.User.ID != user || answer.User.Team == "" {
		return "", errors.New("users.info의 응답에 사용자나 팀이 없음")
	}
	member := "slack:" + answer.User.Team + "/" + user
	if answer.User.IsBot {
		member = ""
	}
	s.people.Store(user, member)
	return member, nil
}

// direct는 user와의 개인 메시지 방을 연다. 이미 있으면 그 방이다.
func (s *Slack) direct(ctx context.Context, user string) (string, error) {
	var answer struct {
		slackAnswer
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	header, err := call(ctx, s.client, s.token, http.MethodPost, s.method("conversations.open"), struct {
		Users string `json:"users"`
	}{user}, &answer)
	if err == nil {
		err = answer.failure(header)
	}
	if errors.Is(err, errUnknown) { // 방을 두 번 열어도 같은 방이다
		return "", &sendError{err: errors.New("publish: 개인 메시지 방을 열었는지 알 수 없음"), retry: true}
	}
	if err != nil {
		return "", err
	}
	if !directRE.MatchString(answer.Channel.ID) {
		return "", &sendError{err: errors.New("publish: 연 방이 개인 메시지가 아님")}
	}
	return answer.Channel.ID, nil
}

// read는 읽기 메서드를 부른다. 이 메서드들은 JSON 본문을 받지 않는다.
func (s *Slack) read(ctx context.Context, method string, query url.Values, out any, answer *slackAnswer) error {
	header, err := call(ctx, s.client, s.token, http.MethodGet, s.method(method)+"?"+query.Encode(), nil, out)
	if err != nil {
		return err
	}
	return answer.failure(header)
}

// method는 chat.postMessage와 같은 곳의 다른 메서드 주소다.
func (s *Slack) method(name string) string {
	return strings.TrimSuffix(strings.TrimSuffix(s.url, "chat.postMessage"), "/") + "/" + name
}
