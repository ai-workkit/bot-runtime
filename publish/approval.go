package publish

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ai-workkit/bot-approval/signature"
	"github.com/ai-workkit/bot-record/record"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ai-workkit/bot-runtime/publish/document"
	"github.com/ai-workkit/bot-runtime/runrecord"
	"github.com/ai-workkit/bot-runtime/task"
)

const (
	reviewAction = "post_review_comment"
	maxComments  = 30 // 정의의 comment_count 규칙
)

// ReviewDefinition은 ai-workkit/ontology의 actions/post_review_comment.yaml이다. 승인 카드를 다시 만드는 데 쓴다.
// 발급 쪽에서 받지 않고 여기 고정한다. 정의가 바뀌면 registry/actions.json과 함께 고친다.
var ReviewDefinition = signature.ActionDef{
	Action: reviewAction, Version: "a664643c393e7804",
	Description: "PR에 리뷰 요약과 줄 지적을 게시한다",
	Risk:        "low", RevertKind: "action", RevertAction: "dismiss_review_comment",
	Params: []signature.ParamDef{
		{Name: "pr", Type: "object_ref"}, {Name: "head_sha", Type: "sha"},
		{Name: "comments", Type: "attachment"}, {Name: "summary", Type: "markdown"},
	},
}

// NewVerifier는 게시기가 실행하는 액션 하나의 승인 문서만 통과시킨다. keys는 key_id → base64url 공개 키다.
func NewVerifier(keys map[string]string) (*signature.Verifier, error) {
	defs, err := signature.NewActionDefs(ReviewDefinition)
	if err != nil {
		return nil, err
	}
	return signature.NewVerifier(signature.VerifierConfig{
		Keys: keys, MinApprovers: 1, Actions: defs,
		MaxTTL: 30 * time.Minute, ClockSkew: time.Minute, // 정의의 expires_in
	})
}

// Approved는 승인된 리뷰 하나의 게시 요청이다.
type Approved struct {
	BotID string `json:"bot_id"`
	// Task는 이 제안을 낸 실행이다. GitHub Actions에서 도는 봇만 비운다.
	Task *task.Task `json:"task,omitempty"`
	// ProposalID가 있으면 승인 문서를 관문이 채운 표에서 읽는다. Envelope과 함께 쓰지 않는다.
	ProposalID  string            `json:"proposal_id,omitempty"`
	Envelope    []byte            `json:"envelope,omitempty"` // 승인 문서 v2 봉투의 바이트
	Attachments map[string][]byte `json:"attachments"`        // 이름 → 내용
}

// PublishApproved는 서명된 승인 문서의 리뷰를 PR에 올리고 리뷰 id를 돌려준다.
// 오류와 함께 돌려준 id의 리뷰는 올라가 있다. 올리지 않기로 확정한 거부는 온톨로지에 실패로 남긴다.
func (p *Publisher) PublishApproved(ctx context.Context, a Approved) (string, error) {
	now := time.Now
	if p.now != nil {
		now = p.now
	}
	started := now()
	envelope, err := p.envelope(ctx, a)
	if err != nil {
		return "", err
	}
	verified, err := p.Verifier.Verify(envelope, started)
	if err != nil {
		return "", reject(ruleApproval, "%v", err)
	}
	doc := verified.Payload
	if a.ProposalID != "" && doc.ProposalID != a.ProposalID {
		return "", reject(ruleApproval, "다른 제안의 승인 문서")
	}
	if doc.Action != reviewAction {
		return "", reject(ruleApproval, "게시기가 실행하지 않는 액션 %s", doc.Action)
	}
	c := claim{key: "proposal:" + doc.ProposalID, nonce: doc.Nonce, botID: a.BotID}
	target, r, err := p.approvedReview(ctx, a, doc)
	var id string
	if err == nil {
		id, err = p.once(ctx, c, func(ctx context.Context) (string, error) {
			return p.GitHub.postReview(ctx, target.Repository, target.Number, r)
		})
	}
	if err != nil {
		return "", p.refuse(ctx, verified, c, started, now(), err)
	}
	// 다시 읽기에 실패해도 리뷰는 올라가 있다. id가 기록에 없으면 dismiss_review_comment로 철회할 수 없다.
	runrecord.Set(ctx, record.Span{record.ProposalID: doc.ProposalID, runrecord.ExternalRef: id})
	readback := p.GitHub.readback(ctx, target.Repository, target.Number, id, r)
	return id, p.settle(ctx, verified, id, started, now(), readback)
}

// approvedReview는 서명을 확인한 문서로 올릴 PR과 리뷰를 정한다.
func (p *Publisher) approvedReview(ctx context.Context, a Approved, doc signature.Payload) (task.Target, review, error) {
	refused := func(err error) (task.Target, review, error) { return task.Target{}, review{}, err }
	def := p.Index.Bot(a.BotID)
	if def == nil || !slices.Contains(def.Actions, doc.Action) {
		return refused(reject(ruleBot, "봇 %s의 켜진 정의에 %s가 없음", a.BotID, doc.Action))
	}
	// 리뷰는 언제나 PR의 외부 글을 읽은 실행이 낸다.
	if err := task.CheckApprovers([]string{task.OriginExternalWorker}, doc.Action, doc.ActionTypeVersion, doc.Approvers); err != nil {
		return refused(reject(ruleApproval, "%v", err))
	}
	r, err := reviewOf(doc, a.Attachments)
	if err != nil {
		return refused(err)
	}
	target, err := p.pullRequest(ctx, a, doc.Target, def.Kind == "external" && def.External.RunsOn == "github_actions")
	if err != nil {
		return refused(err)
	}
	text := rules{target: target, maxChars: serviceMax["github"], linkHosts: []string{"github.com"}}
	if r.Body, err = text.check(r.Body); err != nil {
		return refused(err)
	}
	for i := range r.Comments {
		if r.Comments[i].Body, err = text.check(r.Comments[i].Body); err != nil {
			return refused(err)
		}
	}
	if err := p.allow(ctx, a.BotID, doc.Approvers); err != nil {
		return refused(err)
	}
	return target, r, nil
}

// envelope는 서명을 확인하기 전의 승인 문서다.
func (p *Publisher) envelope(ctx context.Context, a Approved) ([]byte, error) {
	switch {
	case a.ProposalID == "":
		return a.Envelope, nil
	case len(a.Envelope) > 0:
		return nil, reject(ruleApproval, "제안 id와 승인 문서를 함께 받음")
	case p.Documents == nil:
		return nil, reject(ruleApproval, "승인 문서를 읽을 곳이 없음")
	}
	answer, err := p.Documents.Read(ctx, a.ProposalID)
	if errors.Is(err, document.ErrNotReady) || err == nil && len(answer.Envelope) == 0 {
		return nil, reject(ruleApproval, "제안 %s의 승인 문서가 없음", a.ProposalID)
	}
	return answer.Envelope, err
}

// reviewOf는 승인 문서와 첨부에서 리뷰를 만든다.
func reviewOf(doc signature.Payload, files map[string][]byte) (review, error) {
	params := map[string]string{}
	for _, param := range doc.Params {
		if value, ok := param.StringValue(); ok {
			params[param.Name()] = value
		}
	}
	switch {
	case params["pr"] != doc.Target:
		return review{}, reject(ruleApproval, "pr이 승인 문서의 대상과 다름")
	case params["head_sha"] == "" || params["head_sha"] != doc.BoundSHA:
		return review{}, reject(ruleApproval, "head_sha가 승인한 커밋과 다름")
	case strings.TrimSpace(params["summary"]) == "":
		return review{}, reject(ruleApproval, "summary가 비어 있음")
	case len(doc.Attachments) != 1 || doc.Attachments[0].Name != params["comments"]:
		return review{}, reject(ruleAttachment, "첨부는 comments 하나여야 함")
	}
	want, data := doc.Attachments[0], files[params["comments"]]
	if sum := sha256.Sum256(data); int64(len(data)) != want.Size || hex.EncodeToString(sum[:]) != want.SHA256 {
		return review{}, reject(ruleAttachment, "%s의 크기나 해시가 승인 문서와 다름", want.Name)
	}
	r := review{CommitID: doc.BoundSHA, Event: "COMMENT", Body: params["summary"]}
	if err := json.Unmarshal(data, &r.Comments, json.RejectUnknownMembers(true)); err != nil || r.Comments == nil {
		return review{}, reject(ruleAttachment, "%s가 줄 지적 배열이 아님", want.Name)
	}
	if len(r.Comments) > maxComments {
		return review{}, reject(ruleAttachment, "줄 지적 %d개. 상한은 %d개", len(r.Comments), maxComments)
	}
	return r, nil
}

// pullRequest는 승인 문서의 대상 pr:<저장소>#<번호>를 읽는다. 저장소는 소유자/이름이나 GitHub node id다.
// 실행을 부른 PR과 다르면 거부한다.
func (p *Publisher) pullRequest(ctx context.Context, a Approved, id string, fromActions bool) (task.Target, error) {
	rest, isPR := strings.CutPrefix(id, "pr:")
	repository, digits, _ := strings.Cut(rest, "#")
	number, err := strconv.ParseInt(digits, 10, 64)
	if !isPR || repository == "" || err != nil || number < 1 {
		return task.Target{}, reject(ruleApproval, "대상이 PR이 아님")
	}
	var from *task.Target
	if a.Task != nil && a.Task.BotID == a.BotID {
		run, err := p.origin(ctx, *a.Task)
		if err != nil {
			return task.Target{}, err
		}
		from = run.ReplyTo
	}
	if from == nil && (a.Task != nil || !fromActions) {
		return task.Target{}, reject(rulePlace, "제안한 실행을 부른 PR을 알 수 없음")
	}
	if !strings.Contains(repository, "/") {
		if repository, err = p.GitHub.repositoryName(ctx, repository); err != nil {
			return task.Target{}, err
		}
	}
	if from != nil && (from.Kind != "github" || !strings.EqualFold(from.Repository, repository) || from.Number != number) {
		return task.Target{}, reject(rulePlace, "승인 문서의 PR이 실행을 부른 PR과 다름")
	}
	return task.Target{Kind: "github", Repository: repository, Number: number}, nil
}

// claim은 게시 하나를 가리킨다. nonce는 승인 문서로 올릴 때만 있다.
type claim struct{ key, nonce, botID string }

// ledger는 무엇을 올렸는지 남긴다.
type ledger interface {
	// Claim은 처음 부른 쪽에만 fresh를 준다. 이미 올렸으면 그 ref를 준다.
	Claim(ctx context.Context, c claim) (ref string, fresh bool, err error)
	// Interject는 Claim과 같지만 room의 하루 상한에 닿았으면 차지하지 않고 *limitError를 준다.
	Interject(ctx context.Context, c claim, room string, limit int) (ref string, fresh bool, err error)
	Sent(ctx context.Context, c claim, ref string) error
	Release(ctx context.Context, c claim) error
	// Refuse는 아무도 차지하지 않은 c를 앞으로도 올리지 않게 막는다. 전에 막았으면 그때의 이유를 준다.
	// 올렸거나 올렸는지 모르는 게시, 다른 게시가 쓴 nonce면 held가 false다.
	Refuse(ctx context.Context, c claim, reason string) (first string, held bool, err error)
}

const (
	sentWait  = 2 * time.Minute // 주 노드가 바뀌는 시간보다 길게 잡은 값이고 측정값이 아니다. 활동의 시간 상한이 먼저 올 수 있다
	sentRetry = time.Second
)

// errNotHeld는 남길 자리를 이 시도가 갖고 있지 않은 것이다. 다시 해도 같다.
var errNotHeld = errors.New("차지한 행이 없음")

// once는 c를 먼저 차지한 때만 post를 부른다. 올라가지 않은 것이 확실한 실패일 때만 자리를 돌려놓는다.
func (p *Publisher) once(ctx context.Context, c claim, post func(context.Context) (string, error)) (string, error) {
	return p.onceBy(ctx, p.Once.Claim, c, post)
}

// onceBy는 take로 자리를 차지하는 once다.
func (p *Publisher) onceBy(ctx context.Context, take func(context.Context, claim) (string, bool, error), c claim, post func(context.Context) (string, error)) (string, error) {
	ref, fresh, err := take(ctx, c)
	switch {
	case err != nil:
		return "", err
	case ref != "":
		return ref, nil
	case !fresh:
		return "", fmt.Errorf("%w: %s를 보내다 멈춘 기록이 있음", errUnknown, c.key)
	}
	ref, err = post(ctx)
	var unsent *sendError
	var rejected *RejectError
	switch {
	case errors.As(err, &unsent), errors.As(err, &rejected):
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout) // 보낸 뒤에 취소돼도 결과는 남긴다
		defer cancel()
		if released := p.Once.Release(ctx, c); released != nil {
			return "", fmt.Errorf("%w: %w: %w", errUnknown, err, released) // 자리가 남아 다시 보낼 수 없다
		}
		return "", err
	case err != nil:
		return "", err
	}
	if err := p.sent(ctx, c, ref); err != nil {
		return "", fmt.Errorf("%w: %s로 올렸지만 남기지 못함: %w", errUnknown, ref, err)
	}
	return ref, nil
}

// sent는 올린 결과를 남긴다. 다음 시도는 올렸는지 알 수 없으므로, DB가 끊겼으면 이 시도의 시간이 남은 동안 다시 남긴다.
func (p *Publisher) sent(ctx context.Context, c claim, ref string) error {
	ctx, cancel := context.WithTimeout(ctx, sentWait)
	defer cancel()
	from := context.WithoutCancel(ctx) // 보낸 뒤에 취소돼도 한 번은 남긴다
	for {
		try, cancel := context.WithTimeout(from, requestTimeout)
		err := p.Once.Sent(try, c, ref)
		cancel()
		if err == nil || errors.Is(err, errNotHeld) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(sentRetry):
			from = ctx
		}
	}
}

// Once는 publication 표다.
type Once struct{ pool *pgxpool.Pool }

// OpenOnce는 연결 풀을 열고 표를 읽을 수 있는지 확인한다.
func OpenOnce(ctx context.Context, connString string) (*Once, error) {
	pool, err := pgxpool.New(ctx, connString)
	if err != nil {
		return nil, fmt.Errorf("publish: 연결 설정: %w", err)
	}
	if _, err := pool.Exec(ctx, "SELECT key, nonce, bot_id, external_ref, sent_at, refused, interject_room, interject_day FROM publication LIMIT 0"); err != nil {
		pool.Close()
		return nil, fmt.Errorf("publish: 게시 기록 표: %w", err)
	}
	return &Once{pool}, nil
}

// Close는 연결 풀을 닫는다.
func (o *Once) Close() { o.pool.Close() }

// Claim은 행을 넣은 쪽에만 fresh를 준다. nonce만 겹치면 다른 제안이 같은 승인 문서를 쓴 것이라 거부한다.
func (o *Once) Claim(ctx context.Context, c claim) (ref string, fresh bool, err error) {
	tag, err := o.pool.Exec(ctx,
		"INSERT INTO publication (key, nonce, bot_id) VALUES ($1, nullif($2, ''), $3) ON CONFLICT DO NOTHING", c.key, c.nonce, c.botID)
	if err != nil {
		return "", false, fmt.Errorf("publish: 게시 차지: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return "", true, nil
	}
	ref, found, err := o.taken(ctx, c)
	if err == nil && !found { // 그 사이 다른 시도가 행을 지웠다. 다시 시도하면 차지한다
		err = errors.New("publish: 게시 기록 읽기: 차지한 행이 없어짐")
	}
	return ref, false, err
}

// taken은 c나 그 nonce를 이미 차지한 행을 읽는다. 다른 제안이 쓴 nonce와 올리지 않기로 막은 제안이면 거부다.
func (o *Once) taken(ctx context.Context, c claim) (ref string, found bool, err error) {
	var key, refused string
	err = o.pool.QueryRow(ctx, `
SELECT key, coalesce(external_ref, ''), coalesce(refused, '') FROM publication
 WHERE key = $1 OR nonce = nullif($2, '') ORDER BY key = $1 DESC LIMIT 1`, c.key, c.nonce).Scan(&key, &ref, &refused)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("publish: 게시 기록 읽기: %w", err)
	case key != c.key:
		return "", false, reject(ruleApproval, "이미 쓴 nonce")
	case refused != "":
		return "", false, reject(ruleApproval, "올리지 않기로 남긴 제안: %s", refused)
	}
	return ref, true, nil
}

// Refuse는 올리지 않는다는 행을 넣는다. 승인된 게시에만 쓴다.
func (o *Once) Refuse(ctx context.Context, c claim, reason string) (first string, held bool, err error) {
	if _, err := o.pool.Exec(ctx, "INSERT INTO publication (key, nonce, bot_id, refused) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING",
		c.key, c.nonce, c.botID, reason); err != nil {
		return "", false, fmt.Errorf("publish: 게시 막기: %w", err)
	}
	err = o.pool.QueryRow(ctx, "SELECT refused FROM publication WHERE key = $1 AND nonce = $2 AND refused IS NOT NULL", c.key, c.nonce).Scan(&first)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("publish: 게시 기록 읽기: %w", err)
	}
	return first, true, nil
}

// Sent는 올린 글의 id를 남긴다.
func (o *Once) Sent(ctx context.Context, c claim, ref string) error {
	// 커밋한 뒤 답을 받지 못하고 다시 부른 것도 성공이다
	return o.one(ctx, "UPDATE publication SET external_ref = $2, sent_at = now() WHERE key = $1 AND coalesce(external_ref, $2) = $2", c.key, ref)
}

// Release는 보내지 않은 게시의 행을 지운다.
func (o *Once) Release(ctx context.Context, c claim) error {
	return o.one(ctx, "DELETE FROM publication WHERE key = $1 AND external_ref IS NULL", c.key)
}

func (o *Once) one(ctx context.Context, sql string, args ...any) error {
	tag, err := o.pool.Exec(ctx, sql, args...)
	if err == nil && tag.RowsAffected() != 1 {
		err = errNotHeld
	}
	if err != nil {
		return fmt.Errorf("publish: 게시 기록: %w", err)
	}
	return nil
}
