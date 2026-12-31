package botdef

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWarnings(t *testing.T) {
	const doc = "doc-answer/bot.yaml"
	const owner, date = "business_owner: config.doc_answer_business_owner\n", "review_by: \"2027-06-30\"\n"
	day := func(text string) time.Time {
		at, err := time.Parse(time.RFC3339, text)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	for _, c := range []struct {
		name   string
		change func(*testing.T, string)
		now    time.Time
		want   string // 비면 경고가 없어야 한다
	}{
		{"그날까지는 지나지 않음", nil, day("2027-06-30T23:59:59Z"), ""},
		{"다음 날", nil, day("2027-07-01T00:00:00Z"), "/review_by: 재확인 날짜 2027-06-30이 지남"},
		{"날짜는 UTC로 셈", nil, day("2027-07-01T08:59:59+09:00"), ""},
		{"업무 책임자 없음", func(t *testing.T, dir string) { edit(t, dir, doc, owner, "") }, day("2027-01-01T00:00:00Z"), "/business_owner: 이 봇이 아직 필요한지"},
		{"재확인 날짜 없음", func(t *testing.T, dir string) { edit(t, dir, doc, date, "") }, day("2027-01-01T00:00:00Z"), "/review_by: 재확인 날짜가 없음"},
		{"꺼진 정의도 알림", func(t *testing.T, dir string) { edit(t, dir, doc, "enabled: true", "enabled: false") }, day("2028-01-01T00:00:00Z"), "/review_by: 재확인 날짜 2027-06-30이 지남"},
		{"다시 부를 수 없는 토큰 상한", tokens(doc, "60000", "33023"), day("2027-01-01T00:00:00Z"), "/budget/max_tokens_per_run: 33023이면 "},
		{"입력을 빼면 다시 부를 수 있는 상한", tokens(doc, "60000", "33024"), day("2027-01-01T00:00:00Z"), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := copyExamples(t)
			if c.change != nil {
				c.change(t, dir)
			}
			defs, invalid, err := Lint(dir)
			if err != nil || len(invalid) > 0 {
				t.Fatalf("경고일 뿐 검사는 통과해야 함: %v, %v", invalid, err)
			}
			defs = slices.DeleteFunc(defs, func(d *Definition) bool { return d.ID != "doc-answer" })
			got := Warnings(dir, defs, c.now)
			if c.want == "" {
				if len(got) > 0 {
					t.Errorf("경고 %q", got)
				}
				return
			}
			if want := filepath.Join(dir, "doc-answer", "bot.yaml") + ": " + c.want; len(got) != 1 || !strings.HasPrefix(got[0], want) {
				t.Errorf("경고 %q, 기대값 %q", got, want)
			}
		})
	}
}

func tokens(file, old, limit string) func(*testing.T, string) {
	return func(t *testing.T, dir string) {
		edit(t, dir, file, "max_tokens_per_run: "+old, "max_tokens_per_run: "+limit)
	}
}

// 모델이 없는 정의의 0과, 실행 전체를 예약해 상한을 올려도 다시 부르지 못하는 에이전트에는 알리지 않는다.
func TestWarnings_TokensOnlyDeclarative(t *testing.T) {
	dir := copyExamples(t)
	tokens("code-research/bot.yaml", "400000", "1000")(t, dir)
	defs, invalid, err := Lint(dir)
	if err != nil || len(invalid) > 0 {
		t.Fatal(invalid, err)
	}
	if got := Warnings(dir, defs, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)); len(got) > 0 {
		t.Errorf("경고 %q", got)
	}
}

// 공개 저장소에 사람의 이름, 메일, 계정을 적지 못한다.
func TestBusinessOwnerIsReference(t *testing.T) {
	cases := []testCase{{"참조", "declarative", map[string]any{"business_owner": "config.docs_owner"}, nil}}
	for _, v := range []string{"Hong Gildong", "홍길동", "someone@example.com", "@someone", "someone", "docs-team", "config.", "config.a@example.com"} {
		cases = append(cases, testCase{v, "declarative", map[string]any{"business_owner": v}, []string{"/business_owner pattern"}})
	}
	run(t, cases)
}

func TestReviewByFormat(t *testing.T) {
	var cases []testCase
	for _, v := range []string{"2027-6-30", "2027-13-01", "2027-06-32", "2027-06-30T00:00:00Z", "내년"} {
		cases = append(cases, testCase{v, "declarative", map[string]any{"review_by": v}, []string{"/review_by pattern"}})
	}
	run(t, cases)
}

func TestLintDefinitionValues(t *testing.T) {
	const doc = "doc-answer/bot.yaml"
	for _, c := range []struct {
		name, file, old, new string
		want                 []string
	}{
		{"없는 날짜", doc, `"2027-06-30"`, `"2027-02-30"`, []string{doc + " /review_by review_by"}},
		{"추론 강도 없는 선언형", doc, "    reasoning_effort: medium\n", "", []string{doc + " /models/0/reasoning_effort reasoning_effort"}},
		{"추론 강도 없는 에이전트는 통과", "code-research/bot.yaml", "enabled: true", "enabled: false", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := copyExamples(t)
			edit(t, dir, c.file, c.old, c.new)
			if got := findings(t, dir); !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
