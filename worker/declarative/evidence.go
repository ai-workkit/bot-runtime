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
	unknown bool // 객체를 읽어 내지 못한 결과가 있음
}

// maxEvidence는 output.v1의 evidence_refs와 온톨로지의 방 게시 확인이 받는 수다.
const maxEvidence = 100

func (e *evidence) add(tool, result string) {
	read, ok := objects[tool]
	if !ok {
		e.unknown = true
		return
	}
	refs, ok := read([]byte(result))
	if !ok {
		e.unknown = true
		return
	}
	for _, ref := range refs {
		switch {
		case slices.Contains(e.refs, ref):
		case len(e.refs) == maxEvidence:
			e.unknown = true
			return
		default:
			e.refs = append(e.refs, ref)
		}
	}
}

// objects는 도구 결과에서 온톨로지 객체의 id를 읽는 법이다. 여기 없는 도구는 어떤 객체를 돌려줬는지 모르는 것으로 본다.
// id의 형식은 ontology docs/design/collect-github.md, collect-issue.md.
var objects = map[string]func([]byte) (refs []string, ok bool){
	"read_issue":         issueRef,
	"read_pull_request":  pullRequestRef,
	"slow_endpoints":     queryRefs,
	"board_team":         queryRefs,
	"board_issues":       queryRefs,
	"board_issue_prs":    queryRefs,
	"board_issue_checks": queryRefs,
}

// objectID는 output.v1의 evidence_refs와 같은 형식이다.
var objectID = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}:[^\x00-\x1f\x7f-\x9f]+$`)

// queryRefs는 저장된 질의가 돌려준 객체 전부의 id다. 응답의 형식은 ontology docs/design/stored-queries.md.
func queryRefs(result []byte) ([]string, bool) {
	var answer struct {
		Objects []struct {
			ID string `json:"id"`
		} `json:"objects"`
		Next *string `json:"next"`
	}
	if err := json.Unmarshal(result, &answer); err != nil || answer.Objects == nil || answer.Next == nil || *answer.Next != "" {
		return nil, false
	}
	refs := make([]string, len(answer.Objects))
	for i, o := range answer.Objects {
		if !objectID.MatchString(o.ID) || utf8.RuneCountInString(o.ID) > 1024 {
			return nil, false
		}
		refs[i] = o.ID
	}
	return refs, true
}

var nodeID = regexp.MustCompile(`^[A-Za-z0-9_=-]{1,128}$`)

// issueRef는 GitHub 이슈의 id다. 이슈 경로는 PR도 돌려주는데, 그 응답에는 PR의 id에 넣을 저장소의 node_id가 없다.
func issueRef(result []byte) ([]string, bool) {
	var issue struct {
		NodeID      string         `json:"node_id"`
		PullRequest jsontext.Value `json:"pull_request"`
	}
	err := json.Unmarshal(result, &issue)
	return []string{"issue:" + issue.NodeID}, err == nil && issue.PullRequest == nil && nodeID.MatchString(issue.NodeID)
}

func pullRequestRef(result []byte) ([]string, bool) {
	var pr struct {
		Number int64 `json:"number"`
		Base   struct {
			Repo struct {
				NodeID string `json:"node_id"`
			} `json:"repo"`
		} `json:"base"`
	}
	err := json.Unmarshal(result, &pr)
	return []string{fmt.Sprintf("pr:%s#%d", pr.Base.Repo.NodeID, pr.Number)}, err == nil && pr.Number > 0 && nodeID.MatchString(pr.Base.Repo.NodeID)
}
