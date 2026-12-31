package telemetry_test

import (
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/gateway/daily"
	"github.com/ai-workkit/bot-runtime/gateway/telemetry"
)

// scrape는 지표의 값을 "이름{이름표}"로 찾게 돌려준다. types는 이름마다의 종류다.
func scrape(t *testing.T, h http.Handler) (values, types map[string]string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("상태 %d", w.Code)
	}
	values, types = map[string]string{}, map[string]string{}
	for line := range strings.Lines(w.Body.String()) {
		fields := strings.Fields(line)
		switch {
		case fields[0] == "#" && fields[1] == "TYPE":
			types[fields[2]] = fields[3]
		case fields[0] != "#":
			values[fields[0]] = fields[1]
		}
	}
	return values, types
}

// 이름, 종류, 이름표, 구간은 대시보드와 경보가 읽는다. 바꾸면 bot-deploy도 바꿔야 한다.
func TestMetrics_Names(t *testing.T) {
	r := telemetry.New(sdktrace.NewTracerProvider().Tracer("test"), daily.NewCounter(), slog.New(slog.DiscardHandler))
	values, types := scrape(t, r.Metrics())
	if want := map[string]string{"bot_gateway_received_total": "counter", "bot_gateway_ack_seconds": "histogram"}; !maps.Equal(types, want) {
		t.Errorf("지표 %v, 기대값 %v", types, want)
	}
	// 받은 것이 없어도 0으로 나온다
	want := map[string]string{}
	for _, source := range []string{"slack", "github", "jira"} {
		for _, result := range []string{"stored", "duplicate", "rejected_signature", "rejected_size", "rejected_body", "forwarded", "ignored", "error"} {
			want[`bot_gateway_received_total{result="`+result+`",source="`+source+`"}`] = "0"
		}
		for _, le := range []string{"0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2", "3", "5", "10", "+Inf"} {
			want[`bot_gateway_ack_seconds_bucket{source="`+source+`",le="`+le+`"}`] = "0"
		}
		want[`bot_gateway_ack_seconds_sum{source="`+source+`"}`] = "0"
		want[`bot_gateway_ack_seconds_count{source="`+source+`"}`] = "0"
	}
	if !maps.Equal(values, want) {
		t.Errorf("줄 %q\n기대값 %q", slices.Sorted(maps.Keys(values)), slices.Sorted(maps.Keys(want)))
	}
}

// 결과마다 하나로 세고, 성공으로 답한 것만 ack 시간에 넣는다.
func TestMetrics_CountsResultsAndAcks(t *testing.T) {
	acked := map[string]bool{
		"slack stored": true, "slack duplicate": true, "slack rejected_body": true, "slack rejected_size": true, "slack forwarded": true, "slack ignored": true,
		"github stored": true, "github duplicate": true, "github rejected_body": true, "github forwarded": true, "github ignored": true,
	}
	for i := range 2 * len(daily.Results) {
		source, other, result := event.SourceSlack, event.SourceGitHub, daily.Results[i/2]
		if i%2 == 1 {
			source, other = other, source
		}
		r := telemetry.New(sdktrace.NewTracerProvider().Tracer("test"), daily.NewCounter(), slog.New(slog.DiscardHandler))
		r.Begin(source, time.Now().Add(-2500*time.Millisecond)).End(result)
		values, _ := scrape(t, r.Metrics())
		for key, got := range values {
			want := "0"
			if key == `bot_gateway_received_total{result="`+string(result)+`",source="`+source+`"}` {
				want = "1"
			}
			if strings.HasPrefix(key, "bot_gateway_received_total") && got != want {
				t.Errorf("%s %s로 끝낸 뒤 %s %s, 기대값 %s", source, result, key, got, want)
			}
		}
		want := "0"
		if acked[source+" "+string(result)] {
			want = "1"
		}
		under, within := values[`bot_gateway_ack_seconds_bucket{source="`+source+`",le="2"}`], values[`bot_gateway_ack_seconds_bucket{source="`+source+`",le="3"}`]
		if under != "0" || within != want {
			t.Errorf("%s %s: 2초 안 %s, 3초 안 %s. 기대값 0, %s", source, result, under, within, want)
		}
		if got := values[`bot_gateway_ack_seconds_count{source="`+other+`"}`]; got != "0" {
			t.Errorf("%s %s: %s의 ack %s", source, result, other, got)
		}
	}
}
