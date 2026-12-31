package opsboard

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/ai-workkit/bot-record/record"
	"github.com/ai-workkit/ops-board/alert"
	"github.com/ai-workkit/ops-board/card"
	"github.com/ai-workkit/ops-board/rules"
	opsrecord "github.com/ai-workkit/ops-board/runrecord"
	"go.temporal.io/sdk/activity"

	"github.com/ai-workkit/bot-runtime/runrecord"
)

// maxCards는 글 하나에 넣는 카드 수다. 나머지는 내보낸 것으로 남기지 않아 다음 예약에 나간다.
const maxCards = 3

// burn은 SLO를 판정해 알림 상태를 바꾸고, 새로 낼 알림의 카드를 글 하나로 만든다. 낼 것이 없으면 빈 글이다.
// 같은 실행(runID)의 앞선 시도가 남긴 알림이 있으면 판정하지 않고 그 알림을 다시 낸다.
func (h *Handler) burn(ctx context.Context, runID string, now time.Time) (string, error) {
	var cards []string
	// 다시 낸 실행은 판정하지 않아 모두 0이다. slos가 0인 것은 이 경우뿐이다.
	counts := map[string]int64{"slos": 0, "page": 0, "ticket": 0, "stopped": 0, "low_traffic": 0, "no_data": 0, "muted": 0}
	status := "success"
	err := h.store(ctx, func(s *alert.Store) error {
		left, err := s.Claimed(ctx, runID)
		if err != nil {
			return err
		}
		if len(left) == 0 {
			cards, status, err = h.fresh(ctx, s, runID, now, counts)
			return err
		}
		for _, n := range left {
			cards = append(cards, h.card(ctx, n, now))
		}
		return ctx.Err()
	})
	if err != nil {
		return "", err
	}

	counts["notices"] = int64(len(cards))
	attrs, err := opsrecord.Own(opsrecord.Run{
		Command: "burn", Status: status, RuleID: h.c.Burn.ID, RuleVersion: h.c.Burn.Version, Counts: counts,
	})
	if err != nil {
		return "", err
	}
	runrecord.Set(ctx, attrs)
	runrecord.Set(ctx, record.Span{record.ExecutionStatus: status})
	return strings.Join(cards, "\n\n"), nil
}

// fresh는 처음부터 판정해 낼 카드와 실행 상태를 돌려주고 판정별 수를 counts에 적는다.
// 조회가 하나라도 실패하면 상태를 바꾸지 않는다.
func (h *Handler) fresh(ctx context.Context, s *alert.Store, runID string, now time.Time, counts map[string]int64) ([]string, string, error) {
	rule := h.c.Burn
	results, err := rules.EvaluateBurn(ctx, h.c.Metrics, rule, now)
	if err != nil {
		return nil, "", err
	}
	verdicts := map[rules.BurnVerdict]int64{}
	var signals []alert.Signal
	for _, r := range results {
		verdicts[r.Verdict]++
		signals = append(signals, signal(rule, r))
	}
	silences := h.silences(ctx)
	if err := s.Observe(ctx, signals, now); err != nil {
		return nil, "", err
	}
	due, err := s.Due(ctx, rule.ID)
	if err != nil {
		return nil, "", err
	}
	built := map[string]string{}
	var ids []string
	muted := int64(0)
	for _, n := range due {
		if id, ok := alert.Muted(n, silences, now); ok {
			muted++
			if err := s.RecordMuted(ctx, n, id, now); err != nil {
				return nil, "", err
			}
			continue
		}
		if len(ids) == maxCards {
			continue
		}
		built[n.ID], ids = h.card(ctx, n, now), append(ids, n.ID)
	}
	// 기한이 지났으면 여기서도 실패해, 조회 실패만 적힌 카드를 내보낸 것으로 남기지 않는다.
	mine, err := s.Claim(ctx, runID, ids, now)
	if err != nil {
		return nil, "", err
	}
	var cards []string
	for _, id := range mine {
		cards = append(cards, built[id])
	}

	maps.Copy(counts, map[string]int64{
		"slos": int64(len(results)), "page": verdicts[rules.BurnPage], "ticket": verdicts[rules.BurnTicket],
		"stopped": verdicts[rules.BurnStopped], "low_traffic": verdicts[rules.BurnLowTraffic],
		"no_data": verdicts[rules.BurnNoData], "muted": muted,
	})
	if verdicts[rules.BurnNoData] > 0 {
		return cards, "undecidable", nil
	}
	return cards, "success", nil
}

func (h *Handler) card(ctx context.Context, n alert.Notice, now time.Time) string {
	built := card.Build(ctx, card.Sources{Metrics: h.c.Metrics, Traces: h.c.Traces}, h.c.Card, h.c.Burn, n.Occurrence, now)
	return render(n, built, h.c.Card)
}

// signal은 판정을 알림 신호로 바꾼다. 판정하지 못한 SLO는 앞 상태를 그대로 둔다.
func signal(rule rules.Burn, r rules.BurnResult) alert.Signal {
	s := alert.Signal{RuleID: rule.ID, RuleVersion: rule.Version, Subject: r.ID, Service: r.Service, State: alert.Unknown, Code: r.Code}
	switch r.Verdict {
	case rules.BurnPage, rules.BurnStopped:
		s.State, s.Severity = alert.Firing, alert.Page
	case rules.BurnTicket:
		s.State, s.Severity = alert.Firing, alert.Ticket
	case rules.BurnOK:
		s.State = alert.OK
	}
	return s
}

// silences는 지금 음소거 목록이다. 읽지 못하면 알림을 모두 낸다.
func (h *Handler) silences(ctx context.Context) []alert.Silence {
	if h.c.Silences == nil {
		return nil
	}
	active, err := h.c.Silences.Active(ctx)
	if err != nil {
		if activity.IsActivity(ctx) {
			activity.GetLogger(ctx).Error("음소거를 확인하지 못해 알림을 그대로 냄", "error", err)
		}
		return nil
	}
	return active
}

var kinds = map[string]string{
	alert.KindFired: "새 알림", alert.KindEscalated: "심각도가 오름", alert.KindMuteExpired: "음소거가 끝난 뒤에도 열려 있음",
}

// render는 카드를 Slack 글로 바꾼다. 숫자, 시각, 16진수 trace id와 규칙 파일의 값만 적는다.
// 파드나 ReplicaSet 이름처럼 지표에서 온 글자를 넣으면 외부 글의 출처를 표시해야 한다.
func render(n alert.Notice, c card.Card, rule rules.Card) string {
	i := c.Items
	line := func(name string, s card.State, text func() string) string {
		switch s.Status {
		case card.OK:
			return "• " + name + ": " + text()
		case card.Empty:
			return "• " + name + ": 자료 없음"
		case card.Failed:
			return "• " + name + ": 조회 실패"
		}
		return "• " + name + ": 설정 없음"
	}
	return strings.Join([]string{
		fmt.Sprintf("*[%s] %s* %s", n.Severity, n.Subject, kinds[n.Kind]),
		fmt.Sprintf("서비스 %s, 원인 %s, %d번째 발생, %s", n.Service, n.Code, n.Number, clock(n.FiredAt)),
		line("앞 "+hours(rule.Range), i.Series.State, func() string { return "나쁜 요청이 가장 많을 때 " + percent(peak(i.Series.Points)) }),
		line("앞 1시간", i.Compare.State, func() string {
			return fmt.Sprintf("%s. %s 전에는 %s", ratio(i.Compare.Now), hours(rule.CompareOffset), ratio(i.Compare.Before))
		}),
		line("느린 요청이나 오류의 trace", i.Traces.State, func() string {
			var found []string
			for _, m := range i.Traces.Matches {
				found = append(found, fmt.Sprintf("%s(%.0fms)", m.TraceID, m.DurationMS))
			}
			return strings.Join(found, ", ")
		}),
		line("앞 "+hours(rule.DeployLookback)+"의 배포", i.Deploys.State, func() string {
			return fmt.Sprintf("%d건, 마지막은 %s. 롤백은 보이지 않음", len(i.Deploys.ReplicaSets), i.Deploys.ReplicaSets[0].CreatedAt)
		}),
		line("파드", i.Pods.State, func() string {
			waiting := int64(0)
			for _, count := range i.Pods.Waiting {
				waiting += count
			}
			return fmt.Sprintf("%d개 중 %d개 준비됨, 재시작 %d회, 대기 중인 컨테이너 %d개", *i.Pods.Total, *i.Pods.Ready, *i.Pods.Restarts, waiting)
		}),
	}, "\n")
}

func clock(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

func hours(d time.Duration) string { return fmt.Sprintf("%.4g시간", d.Hours()) }

func ratio(r *card.Ratio) string {
	return fmt.Sprintf("요청 %d건 중 나쁜 요청 %s", r.Requests, percent(r.BadRatio))
}

func percent(v *float64) string {
	if v == nil {
		return "모름"
	}
	return fmt.Sprintf("%.2f%%", *v*100)
}

func peak(points []card.Point) *float64 {
	var top *float64
	for _, p := range points {
		if p.BadRatio != nil && (top == nil || *p.BadRatio > *top) {
			top = p.BadRatio
		}
	}
	return top
}
