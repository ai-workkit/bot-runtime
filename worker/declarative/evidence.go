package declarative

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"unicode/utf8"
)

// evidence는 실행이 도구 결과에서 읽은 객체다. 모델이 답에 적은 근거는 쓰지 않는다.
type evidence struct {
	refs    []string
	unknown bool     // 객체를 읽어 내지 못한 결과가 있음
	unread  []string // 그런 도구와 까닭. 로그에 남으므로 결과의 글을 넣지 않는다
}

// maxEvidence는 output.v1의 evidence_refs와 온톨로지의 방 게시 확인이 받는 수다.
const maxEvidence = 100

// 객체를 다 읽지 못한 까닭이다.
const (
	noReader     = "객체를 읽는 법이 없음"
	unknownShape = "모르는 응답 모양"
	moreFound    = "결과가 더 있음"
	tooMany      = "객체가 100개를 넘음"
)

func (e *evidence) add(tool, result string) {
	read, ok := objects[tool]
	if !ok {
		e.miss(tool, noReader)
		return
	}
	refs, why := read([]byte(result))
	if why != "" {
		e.miss(tool, why)
	}
	for _, ref := range refs {
		switch {
		case slices.Contains(e.refs, ref):
		case len(e.refs) == maxEvidence:
			e.miss(tool, tooMany)
			return
		default:
			e.refs = append(e.refs, ref)
		}
	}
}

func (e *evidence) miss(tool, why string) {
	e.unknown = true
	if line := tool + ": " + why; !slices.Contains(e.unread, line) {
		e.unread = append(e.unread, line)
	}
}

// objects는 도구 결과에서 온톨로지 객체의 id를 읽는 법이다. why가 비어 있지 않으면 다 읽지 못한 것이다.
// 여기 없는 도구는 어떤 객체를 돌려줬는지 모르는 것으로 본다.
// id의 형식은 ontology docs/design/collect-github.md, collect-issue.md.
var objects = map[string]func([]byte) (refs []string, why string){
	"read_issue":         issueRef,
	"read_pull_request":  pullRequestRef,
	"slow_endpoints":     queryRefs,
	"board_team":         queryRefs,
	"board_issues":       queryRefs,
	"board_issue_prs":    queryRefs,
	"board_issue_checks": queryRefs,
	"ontology_search":    searchRefs,
}

// objectID는 output.v1의 evidence_refs와 같은 형식이다.
var objectID = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}:[^\x00-\x1f\x7f-\x9f]+$`)

func isRef(id string) bool { return objectID.MatchString(id) && utf8.RuneCountInString(id) <= 1024 }

// queryRefs는 저장된 질의가 돌려준 객체 전부의 id다. 응답의 형식은 ontology docs/design/stored-queries.md.
func queryRefs(result []byte) ([]string, string) {
	var answer struct {
		Objects []struct {
			ID string `json:"id"`
		} `json:"objects"`
		Next *string `json:"next"`
	}
	if err := json.Unmarshal(result, &answer); err != nil || answer.Objects == nil || answer.Next == nil || *answer.Next != "" {
		return nil, unknownShape
	}
	refs := make([]string, len(answer.Objects))
	for i, o := range answer.Objects {
		if !isRef(o.ID) {
			return nil, unknownShape
		}
		refs[i] = o.ID
	}
	return refs, ""
}

// searchRefs는 검색이 찾은 객체 전부의 id다. 응답의 형식은 ontology docs/design/search.md 「질의 API」.
// 모르는 필드에 다른 객체가 들어 있을 수 있어 아는 필드만 있는 응답을 받는다.
func searchRefs(result []byte) ([]string, string) {
	var answer struct {
		Results []struct {
			Type  *string `json:"type"`
			ID    string  `json:"id"`
			Title *string `json:"title"`
		} `json:"results"`
		More  *bool  `json:"more"`
		Index string `json:"index"`
	}
	if err := json.Unmarshal(result, &answer, json.RejectUnknownMembers(true)); err != nil ||
		answer.Results == nil || answer.More == nil || (answer.Index != "ok" && answer.Index != "unavailable") {
		return nil, unknownShape
	}
	refs := make([]string, len(answer.Results))
	for i, o := range answer.Results {
		if o.Type == nil || o.Title == nil || !isRef(o.ID) {
			return nil, unknownShape
		}
		refs[i] = o.ID
	}
	if *answer.More { // 답이 「더 있다」고 적으면 근거에 없는 객체가 드러난다
		return refs, moreFound
	}
	return refs, ""
}

var nodeID = regexp.MustCompile(`^[A-Za-z0-9_=-]{1,128}$`)

// issueRef는 GitHub 이슈의 id다. 이슈 경로는 PR도 돌려주는데, 그 응답에는 PR의 id에 넣을 저장소의 node_id가 없다.
func issueRef(result []byte) ([]string, string) {
	var issue struct {
		NodeID      string         `json:"node_id"`
		PullRequest jsontext.Value `json:"pull_request"`
	}
	if err := json.Unmarshal(result, &issue); err != nil || issue.PullRequest != nil || !nodeID.MatchString(issue.NodeID) {
		return nil, unknownShape
	}
	return []string{"issue:" + issue.NodeID}, ""
}

func pullRequestRef(result []byte) ([]string, string) {
	var pr struct {
		Number int64 `json:"number"`
		Base   struct {
			Repo struct {
				NodeID string `json:"node_id"`
			} `json:"repo"`
		} `json:"base"`
	}
	if err := json.Unmarshal(result, &pr); err != nil || pr.Number <= 0 || !nodeID.MatchString(pr.Base.Repo.NodeID) {
		return nil, unknownShape
	}
	return []string{fmt.Sprintf("pr:%s#%d", pr.Base.Repo.NodeID, pr.Number)}, ""
}
