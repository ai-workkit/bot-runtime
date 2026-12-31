package botdef

import (
	"fmt"
	"path/filepath"
	"time"
)

// RuleReviewBy는 달력에 없는 재확인 날짜를, RuleReasoningEffort는 추론 강도 없는 선언형 정의를 거부하는 의미 검사 규칙이다.
const (
	RuleReviewBy        = "review_by"
	RuleReasoningEffort = "reasoning_effort"
)

func checkReviewBy(def *Definition, report func(pointer, rule, format string, args ...any)) {
	if def.ReviewBy == "" {
		return
	}
	if _, err := time.Parse(time.DateOnly, def.ReviewBy); err != nil {
		report("/review_by", RuleReviewBy, "달력에 없는 날짜 %q", def.ReviewBy)
	}
}

// checkReasoningEffort가 없으면 병합한 정의가 평가나 실행에서 처음 실패한다(eval.LoadSettings).
func checkReasoningEffort(def *Definition, report func(pointer, rule, format string, args ...any)) {
	if def.Kind == "declarative" && def.Models[0].ReasoningEffort == "" { // 스키마가 모델을 정확히 하나로 정한다
		report("/models/0/reasoning_effort", RuleReasoningEffort, "kind declarative는 추론 강도를 적어야 함")
	}
}

// Warnings는 Lint를 통과한 dir의 정의에서 사람이 볼 문제를 한 줄씩 돌려준다. 날짜가 지났다고 병합이나 실행을 막지 않는다.
// 재확인 날짜는 그날(UTC)까지 유효하다.
func Warnings(dir string, defs []*Definition, now time.Time) []string {
	var lines []string
	today := now.UTC().Format(time.DateOnly)
	for _, def := range defs {
		warn := func(format string, args ...any) {
			lines = append(lines, filepath.Join(dir, def.ID, definitionFile)+": "+fmt.Sprintf(format, args...))
		}
		if def.BusinessOwner == "" {
			warn("/business_owner: 이 봇이 아직 필요한지 답할 업무 책임자가 없음")
		}
		switch {
		case def.ReviewBy == "":
			warn("/review_by: 재확인 날짜가 없음")
		case def.ReviewBy < today:
			warn("/review_by: 재확인 날짜 %s이 지남. 업무 책임자가 아직 필요한지 확인하고 날짜를 옮기거나 봇을 꺼야 함", def.ReviewBy)
		}
	}
	return lines
}
