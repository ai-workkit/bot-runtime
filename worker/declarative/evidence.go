package declarative

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
)

// evidence는 실행이 도구 결과에서 읽은 객체다. 모델이 답에 적은 근거는 쓰지 않는다.
type evidence struct {
	refs    []string
	unknown bool // 객체를 읽어 내지 못한 결과가 있음
}

func (e *evidence) add(tool, result string) {
	read, ok := objects[tool]
	if !ok {
		e.unknown = true
		return
	}
	ref, ok := read([]byte(result))
	if !ok {
		e.unknown = true
		return
	}
	if !slices.Contains(e.refs, ref) {
		e.refs = append(e.refs, ref)
	}
}

// objects는 도구 결과에서 온톨로지 객체의 id를 읽는 법이다. 여기 없는 도구는 어떤 객체를 돌려줬는지 모르는 것으로 본다.
// id의 형식은 ontology docs/design/collect-github.md, collect-issue.md.
var objects = map[string]func([]byte) (ref string, ok bool){
	"read_issue":        issueRef,
	"read_pull_request": pullRequestRef,
}

var nodeID = regexp.MustCompile(`^[A-Za-z0-9_=-]{1,128}$`)

// issueRef는 GitHub 이슈의 id다. 이슈 경로는 PR도 돌려주는데, 그 응답에는 PR의 id에 넣을 저장소의 node_id가 없다.
func issueRef(result []byte) (string, bool) {
	var issue struct {
		NodeID      string         `json:"node_id"`
		PullRequest jsontext.Value `json:"pull_request"`
	}
	err := json.Unmarshal(result, &issue)
	return "issue:" + issue.NodeID, err == nil && issue.PullRequest == nil && nodeID.MatchString(issue.NodeID)
}

func pullRequestRef(result []byte) (string, bool) {
	var pr struct {
		Number int64 `json:"number"`
		Base   struct {
			Repo struct {
				NodeID string `json:"node_id"`
			} `json:"repo"`
		} `json:"base"`
	}
	err := json.Unmarshal(result, &pr)
	return fmt.Sprintf("pr:%s#%d", pr.Base.Repo.NodeID, pr.Number), err == nil && pr.Number > 0 && nodeID.MatchString(pr.Base.Repo.NodeID)
}
