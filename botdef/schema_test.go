package botdef

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"
)

const examplesDir = "../examples/bots"

type doc = map[string]any

func example(t *testing.T, id string) doc {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(examplesDir, id, "bot.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var d doc
	if err := yaml.Unmarshal(data, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func fromYAML(t *testing.T, text string) any {
	t.Helper()
	var v any
	if err := yaml.Unmarshal([]byte(text), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// bases는 예시 셋에 예시가 없는 종류(external, jira, button)를 더한 통과 정의다.
func bases(t *testing.T) map[string]func() doc {
	t.Helper()
	external := func(runsOn string) doc {
		d := example(t, "doc-answer")
		delete(d, "prompt")
		d["kind"] = "external"
		d["external"] = doc{"runs_on": runsOn}
		return d
	}
	return map[string]func() doc{
		"declarative": func() doc { return example(t, "doc-answer") },
		"handler":     func() doc { return example(t, "deploy-verify") },
		"agent":       func() doc { return example(t, "code-research") },
		"temporal":    func() doc { return external("temporal") },
		"actions": func() doc {
			d := external("github_actions")
			d["external"].(doc)["workflow"] = "example-org/example-bot/.github/workflows/review.yml"
			d["triggers"] = []any{}
			d["output"] = doc{"publish": "none"}
			return d
		},
		"jira": func() doc {
			d := example(t, "doc-answer")
			d["triggers"] = []any{fromYAML(t, `{source: jira, events: ["jira:issue_created"], filter: {projects: [config.projects]}}`)}
			return d
		},
		"button": func() doc {
			d := example(t, "doc-answer")
			d["triggers"] = []any{fromYAML(t, `{source: button, app: approval, action_ids: [rerun]}`)}
			return d
		},
	}
}

// at은 "triggers/0/filter" 같은 경로의 객체를 돌려준다.
func at(t *testing.T, d doc, path string) doc {
	t.Helper()
	var cur any = d
	if path != "" {
		for _, token := range strings.Split(path, "/") {
			switch v := cur.(type) {
			case doc:
				cur = v[token]
			case []any:
				i, err := strconv.Atoi(token)
				if err != nil {
					t.Fatal(err)
				}
				cur = v[i]
			}
		}
	}
	obj, ok := cur.(doc)
	if !ok {
		t.Fatalf("객체가 아님: %q", path)
	}
	return obj
}

// set은 경로의 값을 바꾼다. value가 remove면 지운다.
func set(t *testing.T, d doc, path string, value any) {
	t.Helper()
	parent, key := "", path
	if i := strings.LastIndex(path, "/"); i >= 0 {
		parent, key = path[:i], path[i+1:]
	}
	obj := at(t, d, parent)
	if value == remove {
		if _, ok := obj[key]; !ok {
			t.Fatalf("지울 필드가 없음: %q", path)
		}
		delete(obj, key)
		return
	}
	obj[key] = value
}

type removeMarker struct{}

var remove = removeMarker{}

type testCase struct {
	name string
	base string
	edit map[string]any // 경로 -> 값
	// want가 비면 통과해야 한다. 각 항목은 "Path Keyword"이고 Problems에 있어야 한다.
	want []string
}

func run(t *testing.T, cases []testCase) {
	t.Helper()
	all := bases(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := all[tc.base]()
			for path, value := range tc.edit {
				set(t, d, path, value)
			}
			data, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			def, err := Parse("bot.yaml", data)
			if len(tc.want) == 0 {
				if err != nil || def == nil {
					t.Fatalf("통과해야 함: %v", err)
				}
				return
			}
			got := problems(t, def, err)
			for _, want := range tc.want {
				if !slices.Contains(got, want) {
					t.Errorf("%q 없음: %q", want, got)
				}
			}
		})
	}
}

func problems(t *testing.T, def *Definition, err error) []string {
	t.Helper()
	var invalid *InvalidError
	if !errors.As(err, &invalid) {
		t.Fatalf("*InvalidError가 아님: %v", err)
	}
	if def != nil {
		t.Fatal("실패하면 정의는 nil이어야 함")
	}
	var out []string
	for _, p := range invalid.Problems {
		if p.Code != CodeSchema {
			t.Fatalf("Code = %q: %v", p.Code, err)
		}
		out = append(out, p.Path+" "+p.Keyword)
	}
	return out
}

func TestExamplesPass(t *testing.T) {
	files, err := filepath.Glob(examplesDir + "/*/bot.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("예시는 3개여야 함: %q", files)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		def, err := Parse(file, data)
		if err != nil {
			t.Fatal(err)
		}
		if dir := filepath.Base(filepath.Dir(file)); def.ID != dir {
			t.Errorf("id %q != 디렉터리 %q", def.ID, dir)
		}
	}
}

func TestParseFillsDefinition(t *testing.T) {
	data, err := os.ReadFile(examplesDir + "/deploy-verify/bot.yaml")
	if err != nil {
		t.Fatal(err)
	}
	def, err := Parse("bot.yaml", data)
	if err != nil {
		t.Fatal(err)
	}
	if def.Budget.Timeout.Duration != 15*time.Minute || def.Budget.MaxRunsPerDay != 200 || def.Output.MaxChars != 2000 {
		t.Errorf("budget, output = %+v %+v", def.Budget, def.Output)
	}
	post := def.Triggers[1].PostTo
	if post == nil || post.Channel != "config.deploy_report_room" || def.Triggers[1].MissedRun != "skip" {
		t.Errorf("schedule 트리거 = %+v", def.Triggers[1])
	}
}

func TestUnknownFieldsRejected(t *testing.T) {
	var cases []testCase
	for _, c := range []struct{ name, base, object string }{
		{"최상위", "declarative", ""},
		{"version", "declarative", ""},
		{"prompt", "declarative", "prompt"},
		{"agent", "agent", "agent"},
		{"external", "temporal", "external"},
		{"models", "declarative", "models/0"},
		{"output", "declarative", "output"},
		{"budget", "declarative", "budget"},
		{"slack", "declarative", "triggers/0"},
		{"github", "handler", "triggers/0"},
		{"jira", "jira", "triggers/0"},
		{"schedule", "handler", "triggers/1"},
		{"button", "button", "triggers/0"},
		{"slack filter", "declarative", "triggers/0/filter"},
		{"github filter", "handler", "triggers/0/filter"},
		{"jira filter", "jira", "triggers/0/filter"},
		{"post_to", "handler", "triggers/1/post_to"},
	} {
		field := "nope"
		if c.name == "version" {
			field = "version"
		}
		path := strings.TrimPrefix(c.object+"/"+field, "/")
		cases = append(cases, testCase{c.name, c.base, map[string]any{path: "x"}, []string{"/" + path + " additionalProperties"}})
	}
	run(t, cases)
}

func TestBudgetRequired(t *testing.T) {
	var cases []testCase
	for _, path := range []string{
		"budget", "budget/max_concurrency", "budget/max_runs_per_day",
		"budget/max_tokens_per_run", "budget/timeout", "budget/max_cost_per_day",
	} {
		cases = append(cases, testCase{path, "declarative", map[string]any{path: remove}, []string{"/" + path + " required"}})
	}
	run(t, cases)
}

func TestTriggersMinimum(t *testing.T) {
	none := []any{}
	want := []string{"/triggers minItems"}
	var cases []testCase
	for _, base := range []string{"declarative", "handler", "agent", "temporal"} {
		cases = append(cases, testCase{base, base, map[string]any{"triggers": none}, want})
	}
	cases = append(cases,
		// external 블록을 붙인 것만으로는 빈 트리거가 허용되지 않는다.
		testCase{"handler+external", "handler", map[string]any{
			"triggers": none,
			"external": doc{"runs_on": "github_actions", "workflow": "o/r/.github/workflows/w.yml"},
		}, want},
		testCase{"actions", "actions", nil, nil},
		testCase{"actions+trigger", "actions", map[string]any{
			"triggers": []any{fromYAML(t, `{source: button, app: chat, action_ids: [rerun]}`)},
		}, []string{"/triggers maxItems"}},
	)
	run(t, cases)
}

func TestRequiredFields(t *testing.T) {
	var cases []testCase
	for _, c := range []struct{ base, path string }{
		{"declarative", "id"},
		{"declarative", "owner"},
		{"declarative", "tier"},
		{"declarative", "enabled"},
		{"declarative", "kind"},
		{"declarative", "triggers"},
		{"declarative", "models"},
		{"declarative", "tools"},
		{"declarative", "actions"},
		{"declarative", "output"},
		{"declarative", "output/publish"},
		{"declarative", "output/max_chars"},
		{"declarative", "output/link_hosts"},
		{"declarative", "data_scope"},
		{"declarative", "budget"},
		{"declarative", "prompt"},
		{"declarative", "prompt/file"},
		{"declarative", "triggers/0/source"},
		{"declarative", "triggers/0/filter"},
		{"handler", "entry"},
		{"agent", "prompt"},
		{"agent", "agent"},
		{"agent", "agent/cli"},
		{"agent", "agent/sandbox_policy"},
		{"temporal", "external"},
		{"temporal", "external/runs_on"},
		{"actions", "external/workflow"},
		{"declarative", "models/0/provider"},
		{"declarative", "models/0/name"},
		{"declarative", "triggers/0/app"},
		{"declarative", "triggers/0/events"},
		{"declarative", "triggers/0/filter/channels"},
		{"handler", "triggers/0/events"},
		{"handler", "triggers/0/filter"},
		{"handler", "triggers/0/filter/repositories"},
		{"handler", "triggers/1/name"},
		{"handler", "triggers/1/cron"},
		{"handler", "triggers/1/timezone"},
		{"handler", "triggers/1/missed_run"},
		{"handler", "triggers/1/post_to/app"},
		{"handler", "triggers/1/post_to/channel"},
		{"jira", "triggers/0/events"},
		{"jira", "triggers/0/filter"},
		{"jira", "triggers/0/filter/projects"},
		{"button", "triggers/0/app"},
		{"button", "triggers/0/action_ids"},
	} {
		cases = append(cases, testCase{c.base + "/" + c.path, c.base, map[string]any{c.path: remove}, []string{"/" + c.path + " required"}})
	}
	run(t, cases)
}

func TestConditionalFields(t *testing.T) {
	prompt := doc{"file": "prompt.md"}
	agent := doc{"cli": "codex", "sandbox_policy": "read-only-repo"}
	external := doc{"runs_on": "temporal"}
	model := func(name string) any { return doc{"provider": "example-provider", "name": name} }
	var cases []testCase
	forbidden := map[string]map[string]any{
		"declarative": {"entry": "x-entry", "agent": agent, "external": external},
		"handler":     {"prompt": prompt, "agent": agent, "external": external},
		"agent":       {"entry": "x-entry", "external": external},
		"temporal":    {"prompt": prompt, "entry": "x-entry", "agent": agent},
	}
	for base, fields := range forbidden {
		for field, value := range fields {
			cases = append(cases, testCase{base + "+" + field, base, map[string]any{field: value}, []string{"/" + field + " false"}})
		}
	}
	cases = append(cases,
		testCase{"temporal+workflow", "temporal", map[string]any{"external/workflow": "o/r/.github/workflows/w.yml"}, []string{"/external/workflow false"}},
		testCase{"declarative 모델 0개", "declarative", map[string]any{"models": []any{}}, []string{"/models minItems"}},
		testCase{"agent 모델 2개", "agent", map[string]any{"models": []any{model("a"), model("b")}}, []string{"/models maxItems"}},
		testCase{"에이전트에 맡기는 처리기", "handler", map[string]any{"agent": agent, "models": []any{model("a")}, "budget/max_tokens_per_run": 1, "budget/max_cost_per_day": 1}, nil},
		testCase{"모델이 둘인 처리기의 에이전트", "handler", map[string]any{"agent": agent, "models": []any{model("a"), model("b")}, "budget/max_tokens_per_run": 1, "budget/max_cost_per_day": 1}, []string{"/agent false"}},
		testCase{"모델 없이 토큰", "handler", map[string]any{"budget/max_tokens_per_run": 1}, []string{"/budget/max_tokens_per_run const"}},
		testCase{"모델 없이 비용", "handler", map[string]any{"budget/max_cost_per_day": 1}, []string{"/budget/max_cost_per_day const"}},
		testCase{"모델 있는데 토큰 0", "declarative", map[string]any{"budget/max_tokens_per_run": 0}, []string{"/budget/max_tokens_per_run minimum"}},
		testCase{"모델 있는데 비용 0", "declarative", map[string]any{"budget/max_cost_per_day": 0}, []string{"/budget/max_cost_per_day exclusiveMinimum"}},
		testCase{"모델 없이 단계 수", "handler", map[string]any{"budget/max_steps_per_run": 1}, []string{"/budget/max_steps_per_run false"}},
		testCase{"모델 없이 실행당 비용", "handler", map[string]any{"budget/max_cost_per_run": 1}, []string{"/budget/max_cost_per_run false"}},
		testCase{"none+max_chars", "actions", map[string]any{"output/max_chars": 10}, []string{"/output/max_chars false"}},
		testCase{"none+link_hosts", "actions", map[string]any{"output/link_hosts": []any{}}, []string{"/output/link_hosts false"}},
		testCase{"none+post_to", "handler", map[string]any{"output": doc{"publish": "none"}}, []string{"/triggers/1/post_to false"}},
		testCase{"actions publish origin", "actions", map[string]any{"output": doc{"publish": "origin", "max_chars": 10, "link_hosts": []any{}}}, []string{"/output/publish const"}},
		testCase{"message.im+filter", "declarative", map[string]any{"triggers/1/filter": doc{"channels": []any{"config.rooms"}}}, []string{"/triggers/1/filter false"}},
		testCase{"message.im+다른 이벤트", "declarative", map[string]any{"triggers/1/events": []any{"message.im", "app_mention"}}, []string{"/triggers/1/filter required"}},
		testCase{"post_to 없는 schedule", "handler", map[string]any{"triggers/1/post_to": remove}, nil},
	)
	run(t, cases)
}

func TestValueRules(t *testing.T) {
	var cases []testCase
	add := func(base, path string, value any, keyword string) {
		c := testCase{name: path + "=" + strconv.Quote(strings.TrimSpace(toJSON(t, value))), base: base, edit: map[string]any{path: value}}
		if keyword != "" {
			c.want = []string{"/" + path + " " + keyword}
		}
		cases = append(cases, c)
	}

	add("declarative", "id", "ab", "pattern")
	add("declarative", "id", "abc", "")
	add("declarative", "id", strings.Repeat("a", 40), "")
	add("declarative", "id", strings.Repeat("a", 41), "pattern")
	for _, id := range []string{"-abc", "abc-", "a_b", "Abc", "abc\n"} {
		add("declarative", "id", id, "pattern")
	}
	add("declarative", "owner", "team:docs", "pattern")
	add("declarative", "models/0/reasoning_effort", "high", "")
	add("declarative", "models/0/reasoning_effort", "", "pattern")
	add("declarative", "models/0/reasoning_effort", "High", "pattern")
	add("declarative", "models/0/reasoning_effort", 1, "type")
	add("declarative", "enabled", "yes", "type")

	add("declarative", "prompt/file", "prompts/answer.v2.md", "")
	for _, file := range []string{"../prompt.md", "/etc/passwd", ".env", "a/../b", "a/.hidden", `a\b`, "a//b"} {
		add("declarative", "prompt/file", file, "pattern")
	}

	for _, v := range []string{"1s", "9999s", "999m", "24h"} {
		add("declarative", "budget/timeout", v, "")
	}
	for _, v := range []string{"0s", "10000s", "1000m", "25h", "1h30m", "1ms", "90"} {
		add("declarative", "budget/timeout", v, "pattern")
	}
	add("declarative", "budget/max_concurrency", 0, "minimum")
	add("declarative", "budget/max_concurrency", 1001, "maximum")
	add("declarative", "budget/max_concurrency", "4", "type")
	add("declarative", "budget/max_steps_per_run", 1, "")
	add("declarative", "budget/max_steps_per_run", 0, "minimum")
	add("declarative", "budget/max_steps_per_run", 10001, "maximum")
	add("declarative", "budget/max_cost_per_run", 0.5, "")
	add("declarative", "budget/max_cost_per_run", 0, "exclusiveMinimum")
	add("declarative", "budget/max_cost_per_run", 10001, "maximum")

	cases = append(cases, testCase{"방 id 직접 기입", "declarative",
		map[string]any{"triggers/0/filter/channels": []any{"C0123456789"}},
		[]string{"/triggers/0/filter/channels/0 pattern"}})
	add("handler", "triggers/1/post_to/channel", "C0123456789", "pattern")
	for _, cron := range []string{"@every 1h", "TZ=UTC 0 9 * * 1", "0 0 9 * * 1", "0 9 * *"} {
		add("handler", "triggers/1/cron", cron, "pattern")
	}
	run(t, cases)
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestJiraAndButtonPass(t *testing.T) {
	all := bases(t)
	parsed := map[string]Trigger{}
	for _, base := range []string{"jira", "button"} {
		def, err := Parse("bot.yaml", []byte(toJSON(t, all[base]())))
		if err != nil {
			t.Fatal(err)
		}
		parsed[base] = def.Triggers[0]
	}
	jira, button := parsed["jira"], parsed["button"]
	if jira.Filter == nil || !slices.Equal(jira.Filter.Projects, []string{"config.projects"}) {
		t.Errorf("jira = %+v", jira)
	}
	if button.App != "approval" || !slices.Equal(button.ActionIDs, []string{"rerun"}) {
		t.Errorf("button = %+v", button)
	}
}

// aliasBomb은 아홉 배로 펼쳐지는 별칭을 일곱 번 겹친 문서다.
func aliasBomb() string {
	text := "a0: &a0 [1, 1, 1, 1, 1, 1, 1, 1, 1]\n"
	for i := range 7 {
		item := fmt.Sprintf("*a%d, ", i)
		text += fmt.Sprintf("a%d: &a%d [%s]\n", i+1, i+1, strings.TrimSuffix(strings.Repeat(item, 9), ", "))
	}
	return text
}

func TestYAMLRejected(t *testing.T) {
	for name, text := range map[string]string{
		"빈 문서":    "",
		"주석만":     "# 주석\n",
		"중복 키":    "id: abc\nid: abd\n",
		"문서 둘":    "id: abc\n---\nid: abd\n",
		"뒤 문서 오류": "id: abc\n---\n[\n",
		"문법 오류":   "id: [abc\n",
		"nan":     "max_cost_per_day: .nan\n",
		"inf":     "max_cost_per_day: .inf\n",
		"null 키":  "~: abc\n",
		"자기 별칭":   "tools: &a [*a]\n",
		"별칭 폭증":   aliasBomb(),
		"깊은 중첩":   "tools: " + strings.Repeat("[", 20000) + strings.Repeat("]", 20000) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			def, err := Parse("bot.yaml", []byte(text))
			var invalid *InvalidError
			if def != nil || !errors.As(err, &invalid) {
				t.Fatalf("def = %v, err = %v", def, err)
			}
			if len(invalid.Problems) != 1 || invalid.Problems[0].Code != CodeYAML {
				t.Fatalf("Problems = %+v", invalid.Problems)
			}
			if strings.Contains(err.Error(), "\n") {
				t.Errorf("문제 하나는 한 줄이어야 함: %q", err)
			}
		})
	}
}

// YAML은 따옴표 없는 날짜를 시각으로 읽어 적은 글자와 다른 문자열이 된다. 적은 위치와 함께 거부한다.
func TestYAMLDatesRejected(t *testing.T) {
	data, err := os.ReadFile(examplesDir + "/doc-answer/bot.yaml")
	if err != nil {
		t.Fatal(err)
	}
	edit := func(t *testing.T, old, new string) []byte {
		t.Helper()
		if !strings.Contains(string(data), old) {
			t.Fatalf("예시에 %q가 없음", old)
		}
		return []byte(strings.Replace(string(data), old, new, 1))
	}
	const name, path = "name: example-model", "/models/0/name"
	for _, c := range []struct {
		name, old, new string
		paths          []string
	}{
		{"날짜", name, "name: 2026-01-05", []string{path}},
		{"한 자리 월과 일", name, "name: 2026-1-5", []string{path}},
		{"시각", name, "name: 2026-01-05T10:00:00Z", []string{path}},
		{"시각 태그", name, `name: !!timestamp "2026-01-05"`, []string{path}},
		{"둘", "provider: example-provider\n    " + name, "provider: 2026-01-06\n    name: 2026-01-05", []string{path, "/models/0/provider"}},
		{"별칭", "tools: []", "tools: [&day 2026-01-05, *day]", []string{"/tools/0", "/tools/1"}},
		{"병합 키", name, "<<: {name: 2026-01-05}", []string{path}},
		{"모르는 필드의 문자열이 아닌 키 아래", "tools: []", "tools: []\nextra: {1: {a/b: 2026-01-05}}", []string{"/extra/1/a~1b"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			def, err := Parse("bot.yaml", edit(t, c.old, c.new))
			var invalid *InvalidError
			if def != nil || !errors.As(err, &invalid) {
				t.Fatalf("def = %+v, err = %v", def, err)
			}
			var paths []string
			for _, p := range invalid.Problems {
				if p.Code != CodeYAML || !strings.Contains(p.Reason, "따옴표") {
					t.Errorf("Problem = %+v", p)
				}
				paths = append(paths, p.Path)
			}
			if !slices.Equal(paths, c.paths) {
				t.Errorf("Path = %q, 기대 %q", paths, c.paths)
			}
		})
	}
	for _, quoted := range []string{`"2026-01-05"`, `'2026-01-05'`, "!!str 2026-01-05", "model-2026-01-05"} {
		def, err := Parse("bot.yaml", edit(t, name, "name: "+quoted))
		if err != nil {
			t.Errorf("%s: %v", quoted, err)
			continue
		}
		if want := strings.Trim(strings.TrimPrefix(quoted, "!!str "), `"'`); def.Models[0].Name != want {
			t.Errorf("%s: Name = %q, 기대 %q", quoted, def.Models[0].Name, want)
		}
	}
}

// 별칭과 병합 키는 펼친 값으로 검사한다. 펼친 뒤에도 필수 필드와 모르는 필드 규칙이 그대로 걸린다.
func TestYAMLAliasesAndMergeKeys(t *testing.T) {
	data, err := os.ReadFile(examplesDir + "/doc-answer/bot.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const concurrency = "  max_concurrency: 4\n"
	for _, c := range []struct {
		name, old, new string
		want           []string // 비면 통과
		concurrency    int
	}{
		{"별칭 값", concurrency, "  max_concurrency: &n 4\n", nil, 4},
		{"병합 키", concurrency, "  <<: {max_concurrency: 3}\n", nil, 3},
		{"직접 적은 값이 병합 키보다 우선", concurrency, "  <<: {max_concurrency: 3}\n" + concurrency, nil, 4},
		{"병합해도 빠진 필수 필드", concurrency, "  <<: {max_runs_per_day: 3}\n", []string{"/budget/max_concurrency required"}, 0},
		{"병합으로 들어온 모르는 필드", concurrency, "  <<: {nope: 1}\n" + concurrency, []string{"/budget/nope additionalProperties"}, 0},
		{"정의용 앵커를 둔 모르는 필드", "id: doc-answer\n", "x: &n 4\nid: doc-answer\n", []string{"/x additionalProperties"}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			text := strings.Replace(string(data), c.old, c.new, 1)
			if text == string(data) {
				t.Fatalf("예시에 %q가 없음", c.old)
			}
			def, err := Parse("bot.yaml", []byte(text))
			if len(c.want) > 0 {
				if got := problems(t, def, err); !slices.Equal(got, c.want) {
					t.Errorf("Problems = %q, 기대 %q", got, c.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if def.Budget.MaxConcurrency != c.concurrency {
				t.Errorf("MaxConcurrency = %d, 기대 %d", def.Budget.MaxConcurrency, c.concurrency)
			}
		})
	}
}

// null은 필드를 뺀 것과 다르다. 선택 필드에 적어도 거부한다.
func TestNullRejected(t *testing.T) {
	var cases []testCase
	for _, c := range []struct{ base, path, keyword string }{
		{"declarative", "models/0/name", "type"},
		{"declarative", "models/0/reasoning_effort", "type"},
		{"declarative", "tools", "type"},
		{"declarative", "budget", "type"},
		{"declarative", "budget/timeout", "type"},
		{"declarative", "budget/max_steps_per_run", "type"},
		{"declarative", "triggers/0/filter", "type"},
		{"declarative", "agent", "false"},
		{"handler", "triggers/1/post_to", "type"},
		{"agent", "agent", "type"},
	} {
		cases = append(cases, testCase{c.base + "/" + c.path, c.base, map[string]any{c.path: nil}, []string{"/" + c.path + " " + c.keyword}})
	}
	run(t, cases)
}

func TestAllProblemsReportedInOrder(t *testing.T) {
	d := example(t, "doc-answer")
	delete(d, "budget")
	d["zz\nz"] = 1
	d["a/b~c"] = 1
	d["tier"] = "other"
	def, err := Parse("bots/x/bot.yaml", []byte(toJSON(t, d)))
	got := problems(t, def, err)
	want := []string{"/a~1b~0c additionalProperties", "/budget required", "/tier enum", "/zz\nz additionalProperties"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	lines := strings.Split(err.Error(), "\n")
	if len(lines) != len(want) || lines[1] != "bots/x/bot.yaml: /budget: 필수 필드 누락" {
		t.Errorf("Error() = %q", lines)
	}
}

// 스키마가 Go 타입보다 느슨해지면 조용히 버리지 않고 decode 오류를 낸다.
func TestDecodeMismatch(t *testing.T) {
	loose, err := compileSchema(`{"$schema": "https://json-schema.org/draft/2020-12/schema"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"nope: 1", "budget: {timeout: soon}"} {
		def, err := parse(loose, "bot.yaml", []byte(text))
		var invalid *InvalidError
		if def != nil || !errors.As(err, &invalid) || invalid.Problems[0].Code != CodeDecode {
			t.Errorf("%q: def = %v, err = %v", text, def, err)
		}
	}
}

func TestCompileFailureIsNotInvalidError(t *testing.T) {
	for _, text := range []string{"{", `{"type": 1}`} {
		_, err := compileSchema(text)
		var invalid *InvalidError
		if err == nil || errors.As(err, &invalid) {
			t.Errorf("%q: err = %v", text, err)
		}
	}
}
