package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ai-workkit/bot-runtime/event"
)

type options struct {
	url, listen, dir string
	conns            []int
	dur, wait        time.Duration
	runs, bots       int
}

// Result는 출처 하나, 회차 하나의 결과다. 실패와 늘어난 행은 0이어도 남긴다.
type Result struct {
	Source  string  `json:"source"`
	Conns   int     `json:"conns"` // 답을 기다리는 요청 수
	Run     int     `json:"run"`
	Bots    int     `json:"bots"`
	Seconds float64 `json:"seconds"`

	Acks   int `json:"acks"`   // 재전송 포함
	Resent int `json:"resent"` // ack 가운데 앞과 같은 키로 보낸 것
	Fails  int `json:"fails"`  // 기한 안에 ack를 받지 못한 요청

	AckPerS float64 `json:"ack_per_s"`
	// ack가 하나도 없으면 지연을 적지 않는다.
	P50Ms float64 `json:"p50_ms,omitempty"`
	P99Ms float64 `json:"p99_ms,omitempty"`
	MaxMs float64 `json:"max_ms,omitempty"`

	Rows      int `json:"rows"`       // 이 회차가 만든 inbox 행
	ExtraRows int `json:"extra_rows"` // 같은 키로 늘어난 행
	Lost      int `json:"lost"`       // ack했지만 저장한 행이 없는 키
}

func (r Result) usable() bool { return r.Acks > 0 && r.Fails == 0 && r.ExtraRows == 0 && r.Lost == 0 }

// source는 이벤트를 보내는 쪽이다. send는 ack를 받으면 nil이고, 같은 key와 n이면 같은 본문을 보낸다.
type source struct {
	name   string
	prefix string // 관문이 중복 키를 만들 때 key 앞에 붙이는 글(inbox.SlackKey)
	send   func(ctx context.Context, key string, n int) error
}

// load는 관문이 붙기를 기다려 연결 수와 회차마다 두 출처를 함께 재고 결과를 JSON Lines로 쓴다.
func load(ctx context.Context, o options, count counter, stdout, stderr io.Writer) error {
	secret := rand.Text()
	hooks, err := newGitHub(o.url, []byte(secret), slices.Max(o.conns))
	if err != nil {
		return err
	}
	slack, err := startSlack(o.listen)
	if err != nil {
		return err
	}
	defer slack.stop()
	channels, repos := places(o.bots)
	if err := writeSetup(o.dir, slack, secret, repos); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stderr, "관문을 %s의 환경 변수로 띄우면 시작함. %s 동안 기다림\n", filepath.Join(o.dir, "gateway.env"), o.wait)

	waitCtx, cancel := context.WithTimeout(ctx, o.wait)
	defer cancel()
	if err := hooks.ready(waitCtx); err != nil {
		return err
	}
	if _, err := slack.conn(waitCtx); err != nil {
		return err
	}

	sources := []source{
		{event.SourceSlack, slackAppID + ":", func(ctx context.Context, key string, n int) error {
			return slack.send(ctx, slackBody(key, channels[n%len(channels)]))
		}},
		{event.SourceGitHub, "", func(ctx context.Context, key string, n int) error {
			return hooks.send(ctx, key, githubBody(key, repos[n%len(repos)]))
		}},
	}
	out := json.NewEncoder(stdout)
	bad := 0
	for _, conns := range o.conns {
		for run := 1; run <= o.runs; run++ {
			results := make([]Result, len(sources))
			errs := make([]error, len(sources))
			keys := make([]map[string]bool, len(sources))
			id := "loadgen-" + rand.Text()
			var measuring sync.WaitGroup
			for i, s := range sources {
				measuring.Go(func() { results[i], keys[i], errs[i] = measure(ctx, s, id, conns, o.dur) })
			}
			measuring.Wait()
			if ctx.Err() != nil {
				return errors.New("중간에 멈춰 이 회차의 결과를 쓰지 않음")
			}
			for i, s := range sources {
				found, err := count(ctx, s.name, s.prefix+id)
				if err != nil {
					return err
				}
				r := results[i]
				r.Run, r.Bots = run, o.bots
				r.tally(found, s.prefix, keys[i])
				if err := out.Encode(r); err != nil {
					return err
				}
				if !r.usable() {
					bad++
				}
				if errs[i] != nil {
					_, _ = fmt.Fprintf(stderr, "%s 연결 %d %d회차의 첫 실패: %v\n", s.name, conns, run, errs[i])
				}
			}
		}
	}
	if bad > 0 {
		return fmt.Errorf("결과 %d개에 실패, 늘어난 행, 잃은 이벤트가 있음", bad)
	}
	return nil
}

// measure는 conns개가 각자 답을 받은 뒤 다음을 보내며 dur 동안 잰다. 10건 가운데 1건은 바로 앞의 것을 다시 보낸다.
// 돌려주는 키는 ack를 받은 것이고, 오류는 첫 실패다.
func measure(ctx context.Context, s source, id string, conns int, dur time.Duration) (Result, map[string]bool, error) {
	r := Result{Source: s.name, Conns: conns}
	acked := map[string]bool{}
	var latencies []time.Duration
	var first error
	var mu sync.Mutex
	var sending sync.WaitGroup
	started := time.Now()
	end := started.Add(dur)
	for w := range conns {
		sending.Go(func() {
			for i := 0; ctx.Err() == nil && time.Now().Before(end); i++ {
				seq, resend := i, i%10 == 9
				if resend {
					seq--
				}
				key := fmt.Sprintf("%s-%d-%d", id, w, seq)
				at := time.Now()
				err := s.send(ctx, key, w+seq*conns)
				took := time.Since(at)
				mu.Lock()
				if err == nil {
					acked[key] = true
					latencies = append(latencies, took)
					if resend {
						r.Resent++
					}
				} else {
					r.Fails++
					if first == nil {
						first = err
					}
				}
				mu.Unlock()
				if err != nil {
					time.Sleep(50 * time.Millisecond) // 관문이 없으면 실패를 쉬지 않고 만든다
				}
			}
		})
	}
	sending.Wait()
	r.Seconds = time.Since(started).Seconds()
	slices.Sort(latencies)
	r.Acks = len(latencies)
	r.AckPerS = float64(r.Acks) / r.Seconds
	r.P50Ms, r.P99Ms, r.MaxMs = percentile(latencies, 0.50), percentile(latencies, 0.99), percentile(latencies, 1)
	return r, acked, first
}

func (r *Result) tally(found map[string]tally, prefix string, acked map[string]bool) {
	for _, t := range found {
		r.Rows += t.Rows
		r.ExtraRows += t.Rows - 1
	}
	for key := range acked {
		if found[prefix+key].Stored == 0 {
			r.Lost++
		}
	}
}

// percentile은 sorted에서 p 이상을 덮는 가장 작은 값(nearest-rank)이다. 밀리초.
func percentile(sorted []time.Duration, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	return float64(sorted[int(math.Ceil(p*float64(len(sorted))))-1].Microseconds()) / 1000
}

// writeSetup은 관문에 줄 파일을 새 폴더에 쓴다. 비밀값은 실행마다 새로 만든 가짜다.
func writeSetup(dir string, slack *fakeSlack, secret string, repos []string) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	path := func(name string) string { return filepath.Join(dir, name) }
	var env strings.Builder
	for _, v := range [][2]string{
		{"HTTPS_PROXY", "http://" + slack.address},
		{"EGRESS_ALLOW", openHost + "," + socketHost},
		{"SSL_CERT_FILE", path("slack.pem")},
		{"GATEWAY_SLACK_APP_TOKEN_FILES", path("slack-token")},
		{"GATEWAY_GITHUB_SECRET_FILE", path("github-secret")},
		{"GATEWAY_GITHUB_REPOS", strings.Join(repos, ",")},
	} {
		fmt.Fprintf(&env, "export %s='%s'\n", v[0], strings.ReplaceAll(v[1], "'", `'\''`))
	}
	// gateway.env가 보이면 나머지도 있어야 하므로 마지막에 쓴다.
	for _, f := range [][2]string{{"slack.pem", string(slack.CertPEM)}, {"slack-token", slack.Token}, {"github-secret", secret}, {"gateway.env", env.String()}} {
		if err := os.WriteFile(path(f[0]), []byte(f[1]), 0o600); err != nil {
			return err
		}
	}
	return nil
}
