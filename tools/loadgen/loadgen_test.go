package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/gateway"
	githubhook "github.com/ai-workkit/bot-runtime/gateway/github"
	"github.com/ai-workkit/bot-runtime/gateway/slack"
	"github.com/ai-workkit/bot-runtime/inbox"
)

// store는 고장을 골라 넣을 수 있는 메모리 inbox다.
type store struct {
	mu       sync.Mutex
	rows     []event.Received
	seen     map[string]int
	noDedupe bool // 같은 키도 새 행으로 넣는다
	loseAll  bool // 저장하지 않고 저장했다고 답한다
	failing  string
}

func (s *store) Put(_ context.Context, r event.Received) (inbox.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.Source == s.failing:
		return "", errors.New("저장 실패")
	case s.loseAll:
		return inbox.Stored, nil
	case s.seen[r.Source+r.DedupeKey] > 0 && !s.noDedupe:
		return inbox.Duplicate, nil
	}
	s.seen[r.Source+r.DedupeKey]++
	s.rows = append(s.rows, r)
	return inbox.Stored, nil
}

func (s *store) count(_ context.Context, source, prefix string) (map[string]tally, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := map[string]tally{}
	for _, r := range s.rows {
		if r.Source == source && strings.HasPrefix(r.DedupeKey, prefix) {
			t := found[r.DedupeKey]
			found[r.DedupeKey] = tally{t.Rows + 1, t.Stored + 1}
		}
	}
	return found, nil
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Error(err)
	}
	return string(data)
}

// serveGateway는 dir에 설정이 생기면 그 값으로 실제 관문 패키지를 띄운다.
func serveGateway(ctx context.Context, t *testing.T, listener net.Listener, dir string, s *store, repos []string) {
	for {
		if _, err := os.Stat(filepath.Join(dir, "gateway.env")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	log := slog.New(slog.DiscardHandler)
	hook, err := githubhook.Webhook([]byte(read(t, filepath.Join(dir, "github-secret"))), repos)
	if err != nil {
		t.Error(err)
		return
	}
	server, err := gateway.NewServer(s, log, hook)
	if err != nil {
		t.Error(err)
		return
	}
	var proxy *url.URL
	for line := range strings.Lines(read(t, filepath.Join(dir, "gateway.env"))) {
		if address, ok := strings.CutPrefix(line, "export HTTPS_PROXY='"); ok {
			proxy, _ = url.Parse(strings.TrimSuffix(address, "'\n"))
		}
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(read(t, filepath.Join(dir, "slack.pem"))))
	app, err := slack.New([]byte(read(t, filepath.Join(dir, "slack-token"))), &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: roots}},
	})
	if err != nil {
		t.Error(err)
		return
	}
	var running sync.WaitGroup
	running.Go(func() { app.Run(ctx, s, log) })
	running.Go(func() { _ = server.Serve(listener) })
	<-ctx.Done()
	_ = server.Close()
	running.Wait()
}

// measured는 관문을 s로 띄워 한 번 재고 출처별 결과를 돌려준다.
func measured(t *testing.T, s *store, edit func(*options, *[]string)) (map[string]Result, string, error) {
	t.Helper()
	s.seen = map[string]int{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	o := options{
		url: "http://" + listener.Addr().String(), listen: "127.0.0.1:0", dir: filepath.Join(t.TempDir(), "setup"),
		conns: []int{4}, dur: 300 * time.Millisecond, wait: 10 * time.Second, runs: 1, bots: 6,
	}
	_, repos := places(o.bots)
	if edit != nil {
		edit(&o, &repos)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); serveGateway(ctx, t, listener, o.dir, s, repos) }()
	var stdout, stderr bytes.Buffer
	err = load(t.Context(), o, s.count, &stdout, &stderr)
	cancel()
	<-done
	results := map[string]Result{}
	for dec := json.NewDecoder(&stdout); ; {
		var r Result
		if decErr := dec.Decode(&r); decErr == io.EOF {
			break
		} else if decErr != nil {
			t.Fatal(decErr)
		}
		results[r.Source] = r
	}
	return results, stderr.String(), err
}

func TestLoad(t *testing.T) {
	var s store
	results, stderr, err := measured(t, &s, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	for _, source := range []string{event.SourceSlack, event.SourceGitHub} {
		r := results[source]
		if r.Acks < 40 || r.Resent < r.Acks/12 || r.Resent > r.Acks/10 || r.Rows != r.Acks-r.Resent || r.ExtraRows+r.Lost+r.Fails != 0 {
			t.Errorf("%+v", r)
		}
		if r.P50Ms <= 0 || r.P50Ms > r.P99Ms || r.P99Ms > r.MaxMs || r.Conns != 4 || r.Run != 1 || r.Bots != 6 {
			t.Errorf("%+v", r)
		}
	}
	places := map[string]bool{}
	for _, row := range s.rows {
		if row.Type != "app_mention" && row.Type != "pull_request.opened" {
			t.Fatalf("type %q", row.Type)
		}
		for _, place := range append([]string{repository(1), repository(4)}, channel(0), channel(2), channel(3), channel(5)) {
			if bytes.Contains(row.Body, []byte(`"`+place+`"`)) {
				places[place] = true
			}
		}
	}
	if len(places) != 6 {
		t.Errorf("이벤트를 받은 봇 %v, 기대값 6개", places)
	}
}

func TestLoad_ReportsFaults(t *testing.T) {
	for name, c := range map[string]struct {
		store *store
		edit  func(*options, *[]string)
		check func(slack, github Result) bool
	}{
		"재전송이 행을 늘림": {&store{noDedupe: true}, nil, func(s, g Result) bool {
			return s.ExtraRows == s.Resent && g.ExtraRows == g.Resent && s.Resent > 0 && g.Resent > 0 && s.Lost+g.Lost == 0
		}},
		"ack하고 잃음": {&store{loseAll: true}, nil, func(s, g Result) bool {
			return s.Lost == s.Acks-s.Resent && g.Lost == g.Acks-g.Resent && s.Lost > 0 && g.Lost > 0
		}},
		"GitHub 저장 실패": {&store{failing: event.SourceGitHub}, nil, func(s, g Result) bool {
			return s.usable() && g.Acks == 0 && g.Fails > 0 && g.MaxMs == 0
		}},
		"Slack 저장 실패": {&store{failing: event.SourceSlack}, nil, func(s, g Result) bool {
			return g.usable() && s.Acks == 0 && s.Fails > 0
		}},
		"허용 목록 밖의 202": {&store{}, func(_ *options, repos *[]string) { *repos = []string{"loadgen/other"} }, func(s, g Result) bool {
			return s.usable() && g.Acks == 0 && g.Fails > 0
		}},
	} {
		t.Run(name, func(t *testing.T) {
			results, stderr, err := measured(t, c.store, c.edit)
			if err == nil {
				t.Error("쓸 수 없는 결과인데 오류가 없음")
			}
			if s, g := results[event.SourceSlack], results[event.SourceGitHub]; !c.check(s, g) {
				t.Errorf("slack %+v\ngithub %+v\n%s", s, g, stderr)
			}
		})
	}
}

func TestMeasure_SendsConcurrently(t *testing.T) {
	acks := map[int]int{}
	src := source{"test", "", func(context.Context, string, int) error { time.Sleep(time.Millisecond); return nil }}
	for _, conns := range []int{1, 8} {
		r, acked, err := measure(t.Context(), src, "id", conns, 50*time.Millisecond)
		if err != nil || len(acked) != r.Acks-r.Resent {
			t.Errorf("%+v, 키 %d개, %v", r, len(acked), err)
		}
		acks[conns] = r.Acks
	}
	if acks[8] < 3*acks[1] {
		t.Errorf("연결 수만큼 함께 보내지 않음: %v", acks)
	}
}

// 재전송은 처음 것과 같은 바이트여야 한다.
func TestMeasure_ResendsSameEvent(t *testing.T) {
	first := map[string]int{}
	resent := 0
	src := source{"test", "", func(_ context.Context, key string, n int) error {
		if before, ok := first[key]; ok {
			resent++
			if before != n {
				t.Errorf("%s: n %d, 처음 %d", key, n, before)
			}
		}
		first[key] = n
		time.Sleep(100 * time.Microsecond)
		return nil
	}}
	if _, _, err := measure(t.Context(), src, "id", 1, 50*time.Millisecond); err != nil || resent == 0 {
		t.Errorf("재전송 %d건, %v", resent, err)
	}
}

func TestPercentile(t *testing.T) {
	var sorted []time.Duration
	for i := range 200 {
		sorted = append(sorted, time.Duration(i+1)*time.Millisecond)
	}
	for p, want := range map[float64]float64{0.50: 100, 0.99: 198, 1: 200} {
		if got := percentile(sorted, p); got != want {
			t.Errorf("p%v = %v, 기대값 %v", p, got, want)
		}
	}
	if got := percentile(sorted[:1], 0.99); got != 1 {
		t.Errorf("하나일 때 %v", got)
	}
}

func TestRun_RejectsBeforeConnecting(t *testing.T) {
	for _, key := range []string{"PGHOST", "PGPASSWORD", "PGSERVICE", "PGSSLMODE"} {
		t.Setenv(key, "")
	}
	for name, c := range map[string]struct {
		args   []string
		pghost string
		code   int
	}{
		"외부 관문":      {[]string{"-url", "http://192.0.2.1:8080"}, "127.0.0.1", exitUsage},
		"이름으로 적은 관문": {[]string{"-url", "http://localhost:8080"}, "127.0.0.1", exitUsage},
		"사용자 정보로 속임": {[]string{"-url", "http://127.0.0.1@example.com"}, "127.0.0.1", exitUsage},
		"https":      {[]string{"-url", "https://127.0.0.1:8080"}, "127.0.0.1", exitUsage},
		"모든 주소에서 받음": {[]string{"-listen", "0.0.0.0:0"}, "127.0.0.1", exitUsage},
		"주소 없이 받음":   {[]string{"-listen", ":0"}, "127.0.0.1", exitUsage},
		"연결 0":       {[]string{"-conns", "16,0"}, "127.0.0.1", exitUsage},
		"봇 둘":        {[]string{"-bots", "2"}, "127.0.0.1", exitUsage},
		"외부 DB":      {nil, "192.0.2.1", exitFail},
		"둘째 DB만 외부":  {nil, "127.0.0.1,192.0.2.1", exitFail},
		"유닉스 소켓의 DB": {nil, "/tmp", exitFail},
		"이름으로 적은 DB": {nil, "localhost", exitFail},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PGHOST", c.pghost)
			dir := filepath.Join(t.TempDir(), "setup")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var stdout, stderr bytes.Buffer
			if code := run(ctx, append([]string{"gateway", "-dir", dir}, c.args...), &stdout, &stderr); code != c.code || stdout.Len() > 0 {
				t.Errorf("종료 코드 %d, stdout %q", code, stdout.String())
			}
			if c.code == exitFail && !strings.Contains(stderr.String(), "PGHOST: 루프백 IP") {
				t.Errorf("stderr %q", stderr.String())
			}
			if _, err := os.Stat(dir); err == nil {
				t.Error("설정 폴더를 만듦")
			}
		})
	}
}

// 프록시는 가짜 Slack 말고는 어디로도 잇지 않는다.
func TestProxy_RefusesOtherHosts(t *testing.T) {
	reached := make(chan struct{}, 1)
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close() //nolint:errcheck // 테스트의 끝
	go func() {
		if _, err := other.Accept(); err == nil {
			reached <- struct{}{}
		}
	}()
	s, err := startSlack("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()
	proxy := &url.URL{Scheme: "http", Host: s.address}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 5 * time.Second}
	for _, address := range []string{"https://" + other.Addr().String(), "https://example.com", "https://slack.com:8443"} {
		if _, err := client.Get(address); err == nil || !strings.HasSuffix(err.Error(), "Forbidden") {
			t.Errorf("%s: %v", address, err)
		}
	}
	resp, err := client.Get("http://" + other.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("평문 요청: %s", resp.Status)
	}
	if len(reached) > 0 {
		t.Error("프록시가 다른 주소로 연결함")
	}
}

func TestSetup_KeepsExistingFolder(t *testing.T) {
	dir := t.TempDir()
	if err := writeSetup(dir, &fakeSlack{}, "secret", nil); !errors.Is(err, os.ErrExist) {
		t.Errorf("오류 %v", err)
	}
	if err := writeBots(dir, 3); !errors.Is(err, os.ErrExist) {
		t.Errorf("오류 %v", err)
	}
}

// 정의 300개가 검사를 통과하고, 합성 이벤트마다 정의 하나에만 맞으며, 모든 정의가 이벤트를 받는다.
func TestBots_RouteSyntheticEvents(t *testing.T) {
	const count = 300
	out := filepath.Join(t.TempDir(), "load")
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"bots", "-out", out}, &stdout, &stderr); code != exitOK {
		t.Fatalf("종료 코드 %d, %s", code, stderr.String())
	}
	defs, invalid, err := botdef.Lint(filepath.Join(out, "bots"))
	if err != nil || len(invalid) > 0 {
		t.Fatalf("검사 %v, %v", invalid, err)
	}
	byKind := map[string]int{}
	for _, d := range defs {
		byKind[d.Kind]++
		if queue, err := d.Queue(); err != nil || (queue == "core") != (d.Kind == kindHandler) {
			t.Errorf("%s의 큐 %q, %v", d.ID, queue, err)
		}
		for _, m := range d.Models {
			if m.Provider != "loadgen" {
				t.Errorf("%s의 모델 제공자 %q", d.ID, m.Provider)
			}
		}
	}
	if len(defs) != count || byKind[kindDeclarative] != 100 || byKind[kindHandler] != 100 || byKind[kindAgent] != 100 {
		t.Errorf("정의 %d개, 종류별 %v", len(defs), byKind)
	}
	index, err := dispatch.OpenDefinitions(filepath.Join(out, "bots"), filepath.Join(out, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var page inbox.Page
	add := func(r event.Received) {
		e, err := event.New(r, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		page.Rows = append(page.Rows, inbox.Row{ID: int64(len(page.Rows) + 1), Event: e})
	}
	channels, repos := places(count)
	for i, c := range channels {
		key := "k" + channel(i)
		add(event.Received{Source: event.SourceSlack, App: slackAppID, DedupeKey: key, Tenant: "T0LOADGEN", Type: "app_mention", Body: slackBody(key, c)})
	}
	for i, r := range repos {
		key := "k" + repository(i)
		add(event.Received{Source: event.SourceGitHub, DedupeKey: key, Tenant: "loadgen", Type: "pull_request.opened", Body: githubBody(key, r)})
	}
	routed, err := index.Index().Route(page)
	if err != nil || len(routed.Rejected)+len(routed.Ignored) > 0 {
		t.Fatalf("거부 %v, 버림 %v, %v", routed.Rejected, routed.Ignored, err)
	}
	got := map[string]bool{}
	for _, task := range routed.Tasks {
		got[task.BotID] = true
	}
	if len(routed.Tasks) != count || len(got) != count {
		t.Errorf("작업 %d개, 봇 %d개, 기대값 %d개", len(routed.Tasks), len(got), count)
	}
}
