package agent

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-record/record"

	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/runrecord"
)

// 기록의 비용은 장부가 정산한 사용량을 장부의 단가로 센 값이다. 모르는 사용량은 0이 아니라 빈칸이다.
func TestRun_RecordsUsage(t *testing.T) {
	const (
		claude = `{"type":"result","is_error":false,"result":"답","modelUsage":{"example-model":{"inputTokens":100,"outputTokens":50,"cacheReadInputTokens":20,"cacheCreationInputTokens":3}}}`
		codex  = `{"type":"item.completed","item":{"type":"agent_message","text":"답"}}` + "\n" +
			`{"type":"turn.completed","usage":{"input_tokens":120,"cached_input_tokens":20,"output_tokens":50}}`
	)
	base := record.Span{record.ProviderName: "example", record.RequestModel: "example-model"}
	with := func(input int64, cost float64) []record.Span {
		return []record.Span{{record.ProviderName: "example", record.RequestModel: "example-model",
			record.InputTokens: input, record.OutputTokens: int64(50), record.CostUSD: cost}}
	}
	for name, c := range map[string]struct {
		cli      string
		scenario scenario
		meter    meter
		kind     string // 비면 성공
		want     []record.Span
	}{
		"Claude Code":       {"claude-code", scenario{CLI: "print", Stdout: claude}, meter{}, "", with(123, 100+200+300+50_025)},
		"Codex":             {"codex", scenario{CLI: "print", Stdout: codex}, meter{}, "", with(120, 100+200+50_025)},
		"사용량을 아는 실패":        {"claude-code", scenario{CLI: "print", Stdout: claude, Exit: 1}, meter{}, ErrTypeExit, with(123, 50_625)},
		"사용량을 모르는 성공":       {"claude-code", scenario{CLI: "ok"}, meter{}, "", []record.Span{base}},
		"사용량을 모르는 실패":       {"claude-code", scenario{CLI: "exit3"}, meter{}, ErrTypeExit, []record.Span{base}},
		"장부가 믿지 않는 사용량":     {"claude-code", scenario{CLI: "print", Stdout: claude}, meter{doubt: true}, "", []record.Span{base}},
		"런처의 거부":            {"claude-code", scenario{Launcher: "refuse"}, meter{}, ErrTypeRefused, nil},
		"앞 시도가 토큰을 써서 안 띄움": {"claude-code", scenario{CLI: "ok"}, meter{granted: 999}, ErrTypeBudget, nil},
		"예산의 거부":            {"claude-code", scenario{CLI: "ok"}, meter{refuse: temporal.NewNonRetryableApplicationError("넘음", budget.Exceeded, nil, budget.RunCost)}, budget.Exceeded, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, c.scenario, "claude-code", c.cli)
			f.config.Daily = &c.meter
			r := f.runner(t)
			res, err := f.result(t, r, job(r))
			part := res.Run
			if c.kind == "" && err != nil {
				t.Fatal(err)
			}
			if c.kind != "" {
				wantFailure(t, err, c.kind, false)
				part = runrecord.PartOf(err)
			}
			if c.kind == budget.Exceeded {
				var app *temporal.ApplicationError
				var reason budget.Reason
				if !errors.As(err, &app) || app.Details(&reason) != nil || reason != budget.RunCost {
					t.Errorf("예산이 거부한 이유 %q, %v", reason, err)
				}
			}
			var got []record.Span
			if len(part) > 0 {
				run, err := record.DecodeRun(bytes.NewReader(part))
				if err != nil {
					t.Fatal(err)
				}
				if len(run.Attrs) > 0 {
					t.Errorf("실행의 속성 %v. 처리기의 기록과 부딪힐 수 있음", run.Attrs)
				}
				for _, s := range run.Steps {
					got = append(got, s.Attrs)
					if !s.End.After(s.Start) {
						t.Errorf("단계의 시각 %v ~ %v", s.Start, s.End)
					}
				}
			}
			for _, attrs := range got { // 정수로 적힌 비용은 int64로 읽힌다
				if n, ok := attrs[record.CostUSD].(int64); ok {
					attrs[record.CostUSD] = float64(n)
				}
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("단계 %v\n기대값 %v", got, c.want)
			}
			for _, text := range []string{"답", "질문", "비밀 자료"} {
				if strings.Contains(string(part), text) {
					t.Errorf("기록에 %q가 있음: %s", text, part)
				}
			}
			// 관문의 trace에 붙는 span에도 적으면 Langfuse가 비용을 두 번 더한다
			_, attrs := f.attributes(t)
			for key := range attrs {
				if strings.HasPrefix(key, "gen_ai.") || strings.Contains(key, "cost") {
					t.Errorf("agent span에 %s가 있음", key)
				}
			}
		})
	}
}

// 맡긴 일의 기록도 agent.run과 같고, 답이 형식에 맞지 않아도 쓴 토큰은 남는다.
func TestDelegate_RecordsUsage(t *testing.T) {
	for name, c := range map[string]struct{ answer, kind string }{
		"맞는 답":      {`{"text":"비밀 답"}`, ""},
		"형식에 어긋난 답": {`{"비밀 답":1}`, ErrTypeAnswer},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, scenario{CLI: "print", Stdout: claudeSays(c.answer)}, asHandler...)
			r := f.runner(t)
			a, err := f.delegate(t, r, job(r), question)
			part := a.Run
			if c.kind != "" {
				wantFailure(t, err, c.kind, false)
				part = runrecord.PartOf(err)
			} else if err != nil {
				t.Fatal(err)
			}
			run, err := record.DecodeRun(bytes.NewReader(part))
			if err != nil || len(run.Steps) != 1 || run.Steps[0].Attrs[record.InputTokens] != int64(100) || run.Steps[0].Attrs[record.CostUSD] != int64(50_125) {
				t.Errorf("기록 %s, %v", part, err)
			}
			if strings.Contains(string(part), "비밀 답") || strings.Contains(string(part), "처리기가") {
				t.Errorf("기록에 원문이 있음: %s", part)
			}
		})
	}
}
