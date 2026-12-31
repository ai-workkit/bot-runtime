package triage

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ai-workkit/bot-runtime/task"
)

var teams = map[string]string{
	"pipeline orders-daily": "data-team",
	"source factory-a":      "factory-team",
	"table raw.orders":      "orders-team",
	"table raw.items":       "items-team",
}

func fixed(_ context.Context, kind, name string) (string, error) { return teams[kind+" "+name], nil }

func newTask(body string) task.Task {
	return task.Task{
		TaskID: "failure-triage:test:1", BotID: "failure-triage", BotVersion: "0123456789abcdef",
		Input: &task.Input{BodyRole: "data", BodyOrigin: "github_webhook", Body: jsontext.Value(body)},
	}
}

// 고정 사례는 분류, 근거, 담당이 든 알림 전체를 비교한다.
func TestCases(t *testing.T) {
	data, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name    string         `json:"name"`
		Failure jsontext.Value `json:"failure"`
		Want    string         `json:"want"`
	}
	if err := json.Unmarshal(data, &cases, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			out, proposals, err := (Triage{Team: fixed, Tool: "owner_team"}).Handle(t.Context(), newTask(`{"failure":`+string(c.Failure)+`}`))
			if err != nil || proposals != nil {
				t.Fatalf("제안 %v, 오류 %v", proposals, err)
			}
			if out.Body != c.Want {
				t.Errorf("알림\n%s\n\n기대값\n%s", out.Body, c.Want)
			}
			class, _, _ := strings.Cut(out.Body, "\n")
			seen[class] = true
			// 분류하지 못하면 담당을 조회하지 않으므로 도구의 출처도 없다.
			if asked := slices.Contains(out.BodyOrigins, "tool:owner_team"); asked == strings.HasSuffix(class, unclassified) || out.EvidenceComplete {
				t.Errorf("출처 %q, 근거를 모두 모음 %v", out.BodyOrigins, out.EvidenceComplete)
			}
		})
	}
	if len(seen) != 4 {
		t.Errorf("사례에 나온 분류 %v, 기대값 4개", seen)
	}
}

// 로그와 오류의 글은 비밀값이나 고객 자료일 수 있어 알림과 오류 문구에 옮기지 않는다.
func TestHandle_KeepsLogOut(t *testing.T) {
	const secret = "customer-7788"
	out, _, err := (Triage{Team: fixed, Tool: "owner_team"}).Handle(t.Context(), newTask(
		`{"failure":{"pipeline":"orders-daily","stage":"transform","failed_at":"2026-12-30T01:30:00Z","log":"panic: `+secret+`"}}`))
	if err != nil || strings.Contains(out.Body, secret) {
		t.Errorf("%q, %v", out.Body, err)
	}
}

func TestHandle_Rejects(t *testing.T) {
	const valid = `{"failure":{"pipeline":"orders-daily","stage":"extract","source":"factory-a","sqlstate":"08006","failed_at":"2026-12-30T01:30:00Z","upstreams":[{"table":"raw.orders","due_at":"2026-12-30T01:00:00Z"}]}}`
	for name, c := range map[string]struct{ old, new, want string }{
		"실패 기록 없음":     {`{"failure":`, `{"event":`, "failure가 없음"},
		"모르는 필드":       {`"sqlstate"`, `"sql_state"`, "sql_state"},
		"모르는 단계":       {`"extract"`, `"publish"`, "stage"},
		"원천 이름 없음":     {`"source":"factory-a",`, ``, "source"},
		"실패 시각 없음":     {`"failed_at":"2026-12-30T01:30:00Z",`, ``, "failed_at"},
		"방 전체를 부르는 이름": {`"orders-daily"`, `"<!channel>"`, "pipeline"},
		"줄을 바꾸는 이름":    {`"raw.orders"`, `"raw.orders\n담당: x"`, "table"},
		"들어올 시각 없음":    {`,"due_at":"2026-12-30T01:00:00Z"`, ``, "due_at"},
		"SQLSTATE 형식":  {`"08006"`, `"08006 <!here>"`, "sqlstate"},
	} {
		if !strings.Contains(valid, c.old) {
			t.Fatalf("%s: 바꿀 글이 없음", name)
		}
		out, _, err := (Triage{Team: fixed, Tool: "owner_team"}).Handle(t.Context(), newTask(strings.Replace(valid, c.old, c.new, 1)))
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "<!") {
			t.Errorf("%s: 글 %q, 오류 %v", name, out.Body, err)
		}
	}
	if _, _, err := (Triage{Team: fixed, Tool: "owner_team"}).Handle(t.Context(), task.Task{}); err == nil {
		t.Error("이벤트 없이 시작한 실행이 통과")
	}
}

// 담당을 조회하지 못한 것과 담당이 없는 것은 다르다. 조회 실패는 실행을 실패시켜 다시 시도하게 한다.
func TestHandle_OwnerLookup(t *testing.T) {
	const body = `{"failure":{"pipeline":"orders-daily","stage":"load","sqlstate":"42703","failed_at":"2026-12-30T01:30:00Z"}}`
	down := errors.New("연결 끊김")
	for name, c := range map[string]struct {
		team string
		err  error
		want string
	}{
		"조회 실패":    {"", down, "연결 끊김"},
		"팀 이름이 아님": {"<!channel>", nil, "팀 이름"},
	} {
		h := Triage{Tool: "owner_team", Team: func(context.Context, string, string) (string, error) { return c.team, c.err }}
		if out, _, err := h.Handle(t.Context(), newTask(body)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 글 %q, 오류 %v", name, out.Body, err)
		}
	}
}
