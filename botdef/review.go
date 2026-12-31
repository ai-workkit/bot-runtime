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

// 선언형 실행이 모델 호출 하나에 두는 출력 토큰이다. 측정값이 아닌 설계 값이다. 워커의 예약과 아래 경고가 함께 쓴다.
const (
	MaxReplyTokens = 32_000 // 호출 한 번의 출력 상한. 추론 토큰도 들어간다
	MinReplyTokens = 1_024  // 남은 토큰이 이보다 적으면 부르지 않는다
)

// minRetryTokens보다 작은 max_tokens_per_run이면, 모델을 부르다 워커가 죽은 선언형 실행은 다시 부르지 못한다.
// 죽은 호출은 예약한 만큼 쓴 것으로 세므로(rt-budget.md) 예약 하나와 다시 부를 자리가 함께 들어가야 한다. 입력은 뺀 값이다.
const minRetryTokens = MaxReplyTokens + MinReplyTokens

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

// Warnings는 Lint를 통과한 dir의 정의에서 사람이 볼 문제를 한 줄씩 돌려준다. 날짜가 지났거나 상한이 작다고 병합이나 실행을 막지 않는다.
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
		if limit := def.Budget.MaxTokensPerRun; def.Kind == "declarative" && limit < minRetryTokens {
			warn("/budget/max_tokens_per_run: %d이면 모델을 부르다 워커가 죽은 실행이 다시 부르지 못하고 답 없이 끝남. 다시 부르려면 %d에 한 번 보내는 입력의 두 배를 더한 값 이상이어야 함", limit, minRetryTokens)
		}
	}
	return lines
}
