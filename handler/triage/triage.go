// Package triage는 데이터 파이프라인의 실패를 규칙으로 분류하고 담당 팀을 적는 처리기다. 모델을 부르지 않는다.
// 계약은 docs/design/tasks/rt-triage.md.
package triage

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ai-workkit/bot-runtime/handler"
	"github.com/ai-workkit/bot-runtime/task"
)

const (
	ourCode       = "우리 코드"
	source        = "원천 DB·네트워크"
	upstreamDelay = "상류 지연"
	unclassified  = "미분류"
)

// Triage는 실패 하나를 분류한다.
type Triage struct {
	// Team은 kind(pipeline, source, table)와 이름으로 담당 팀을 찾는다. 담당이 없으면 빈 문자열이다.
	Team func(ctx context.Context, kind, name string) (string, error)
	Tool string // Team이 읽는 도구의 이름. 출력의 출처에 적는다
}

// failure는 이벤트 본문의 failure다. 트리거를 정하면 그 이벤트를 이 형식으로 옮긴다.
type failure struct {
	Pipeline  string     `json:"pipeline"`
	Stage     string     `json:"stage"`    // extract(원천 읽기), transform, load
	Source    string     `json:"source"`   // 원천의 이름. extract면 필수
	SQLState  string     `json:"sqlstate"` // 그 단계의 DB가 돌려준 코드
	Log       string     `json:"log"`
	FailedAt  time.Time  `json:"failed_at"`
	Upstreams []upstream `json:"upstreams"`
}

type upstream struct {
	Table    string    `json:"table"`
	DueAt    time.Time `json:"due_at"`
	LandedAt time.Time `json:"landed_at"` // 들어오지 않았으면 없음
}

// finding은 맞은 규칙 하나다. kind와 name은 담당을 찾을 대상이다.
type finding struct{ class, evidence, kind, name string }

var (
	namePattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	sqlstatePattern = regexp.MustCompile(`^[0-9A-Z]{5}$`)
	// 줄의 처음에 있는 것만 본다. 문장 속의 이름은 처리한 오류일 수 있다.
	codeError = regexp.MustCompile(`(?m)^(?:[A-Za-z_][\w.]*\.)?(panic|SyntaxError|ImportError|ModuleNotFoundError|NameError|AttributeError|TypeError|NullPointerException): `)
	netError  = regexp.MustCompile(`(?i)connection refused|connection reset by peer|connection timed out|no route to host|no such host|could not translate host name|i/o timeout|TLS handshake timeout`)
)

// Handle은 handler.Handler다.
func (h Triage) Handle(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
	if t.Input == nil {
		return task.Output{}, nil, errors.New("이벤트 없이 시작한 실행")
	}
	f, err := parse(t.Input.Body)
	if err != nil {
		return task.Output{}, nil, err
	}
	class, found := classify(f)
	lines := []string{"실패 분류: " + class, fmt.Sprintf("파이프라인: %s (%s)", f.Pipeline, f.Stage)}
	for _, one := range found {
		lines = append(lines, "근거: "+one.evidence)
	}
	if len(found) == 0 {
		lines = append(lines, "근거: 맞는 규칙이 없음")
	}
	result := task.Result{}
	owner := "정하지 않음. 사람이 확인해야 함"
	if class != unclassified {
		if owner, err = h.owners(ctx, found); err != nil {
			return task.Output{}, nil, err
		}
		result.ReadOrigins = []string{task.ToolOrigin(h.Tool)}
	}
	result.Body = strings.Join(append(lines, "담당: "+owner), "\n")
	out, err := t.NewOutput(result)
	return out, nil, err
}

// parse의 오류에는 본문의 값을 넣지 않는다.
func parse(body jsontext.Value) (failure, error) {
	var event struct {
		Failure jsontext.Value `json:"failure"`
	}
	var f failure
	if err := json.Unmarshal(body, &event); err != nil {
		return f, err
	}
	if event.Failure == nil {
		return f, errors.New("본문에 failure가 없음")
	}
	if err := json.Unmarshal(event.Failure, &f, json.RejectUnknownMembers(true)); err != nil {
		return f, err
	}
	switch {
	case !namePattern.MatchString(f.Pipeline):
		return f, errors.New("failure.pipeline이 이름 형식이 아님")
	case !slices.Contains([]string{"extract", "transform", "load"}, f.Stage):
		return f, errors.New("failure.stage는 extract, transform, load 중 하나여야 함")
	case (f.Stage == "extract" || f.Source != "") && !namePattern.MatchString(f.Source):
		return f, errors.New("failure.source가 이름 형식이 아님")
	case f.SQLState != "" && !sqlstatePattern.MatchString(f.SQLState):
		return f, errors.New("failure.sqlstate가 SQLSTATE 형식이 아님")
	case f.FailedAt.IsZero():
		return f, errors.New("failure.failed_at이 없음")
	}
	for _, u := range f.Upstreams {
		if !namePattern.MatchString(u.Table) {
			return f, errors.New("failure.upstreams의 table이 이름 형식이 아님")
		}
		if u.DueAt.IsZero() {
			return f, errors.New("failure.upstreams에 due_at이 없음")
		}
	}
	return f, nil
}

// classify는 맞은 규칙을 모두 돌려준다. 하나도 없거나 서로 다른 분류가 함께 맞으면 미분류다.
func classify(f failure) (string, []finding) {
	var found []finding
	if m := codeError.FindStringSubmatch(f.Log); m != nil {
		found = append(found, finding{ourCode, "로그의 코드 오류: " + m[1], "pipeline", f.Pipeline})
	}
	if f.Stage == "extract" {
		if sourceState(f.SQLState) {
			found = append(found, finding{source, "원천 DB의 SQLSTATE: " + f.SQLState, "source", f.Source})
		}
		if m := netError.FindString(f.Log); m != "" {
			found = append(found, finding{source, "원천을 읽는 단계의 로그: " + strings.ToLower(m), "source", f.Source})
		}
	} else if strings.HasPrefix(f.SQLState, "42") && f.SQLState != "42501" { // 42501은 권한 부족이라 SQL의 잘못이 아니다
		found = append(found, finding{ourCode, "우리 쪽 DB의 SQLSTATE: " + f.SQLState, "pipeline", f.Pipeline})
	}
	for _, u := range f.Upstreams {
		if u.DueAt.Before(f.FailedAt) && (u.LandedAt.IsZero() || u.LandedAt.After(f.FailedAt)) {
			found = append(found, finding{upstreamDelay,
				fmt.Sprintf("상류 테이블 %s: 정해진 시각 %s까지 들어오지 않음", u.Table, u.DueAt.UTC().Format(time.RFC3339)), "table", u.Table})
		}
	}
	if len(found) == 0 || slices.ContainsFunc(found, func(one finding) bool { return one.class != found[0].class }) {
		return unclassified, found
	}
	return found[0].class, found
}

// sourceState는 연결 예외(08), 서버가 멈추거나 시작하는 중(57P01~57P03), 연결 수 초과(53300)다.
func sourceState(code string) bool {
	return strings.HasPrefix(code, "08") || slices.Contains([]string{"57P01", "57P02", "57P03", "53300"}, code)
}

// owners는 맞은 규칙의 담당을 겹치지 않게 모은다. 조회 실패는 담당 없음과 달라 오류로 돌려준다.
func (h Triage) owners(ctx context.Context, found []finding) (string, error) {
	var names []string
	for _, one := range found {
		team, err := h.Team(ctx, one.kind, one.name)
		switch {
		case err != nil:
			return "", fmt.Errorf("담당 팀을 조회하지 못함: %w", err)
		case team == "":
			team = fmt.Sprintf("찾지 못함(%s %s)", one.kind, one.name)
		case !namePattern.MatchString(team):
			return "", errors.New("조회한 값이 팀 이름 형식이 아님")
		}
		if !slices.Contains(names, team) {
			names = append(names, team)
		}
	}
	return strings.Join(names, ", "), nil
}
