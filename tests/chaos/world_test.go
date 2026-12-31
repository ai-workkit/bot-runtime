//go:build integration

package chaos

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

// stage는 실행 하나가 런타임 밖에 남기는 흔적이다.
type stage string

const (
	answering  stage = "모델"
	publishing stage = "게시"
	recording  stage = "기록"
)

type mark struct {
	pr int
	at stage
}

// world는 모델, GitHub, OTLP 수신기를 흉내 내고 PR마다 받은 요청을 센다.
type world struct {
	url      string
	upstream *url.URL
	released chan struct{}

	mu            sync.Mutex
	counts        map[mark]int
	held          map[int]stage
	reached       map[int]chan struct{} // 붙들린 요청이 닿으면 닫힌다
	running, peak int                   // 지금과 가장 많았을 때의 모델 호출 수
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{released: make(chan struct{}), counts: map[mark]int{}, held: map[int]stage{}, reached: map[int]chan struct{}{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /model", w.model)
	mux.HandleFunc("POST /repos/example-org/example-repo/issues/{pr}/comments", w.comment)
	mux.HandleFunc("POST /v1/traces", w.traces)
	server := httptest.NewServer(mux)
	t.Cleanup(func() {
		w.release() // 붙들린 요청이 있으면 서버가 닫히지 않는다
		server.Close()
	})
	w.url = server.URL
	w.upstream, _ = url.Parse(server.URL)
	return w
}

// RoundTrip은 게시기의 주소를 바꾸지 않고 요청을 이 서버로 보낸다.
func (w *world) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = w.upstream.Scheme, w.upstream.Host, ""
	return http.DefaultTransport.RoundTrip(r)
}

// hold는 pr의 at 요청을 release까지 붙든다. 이벤트를 보내기 전에 부른다.
func (w *world) hold(pr int, at stage) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.held[pr], w.reached[pr] = at, make(chan struct{})
}

func (w *world) await(t *testing.T, pr int) {
	t.Helper()
	w.mu.Lock()
	reached := w.reached[pr]
	w.mu.Unlock()
	waitFor(t, fmt.Sprintf("%d번의 요청이 닿음", pr), func() (bool, string) {
		select {
		case <-reached:
			return true, ""
		default:
			return false, "아직"
		}
	})
}

func (w *world) release() {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-w.released:
	default:
		close(w.released)
	}
}

// arrive는 요청을 세고, 붙들 요청이면 풀리거나 부른 쪽이 끊을 때까지 기다린다.
func (w *world) arrive(r *http.Request, pr int, at stage) {
	w.mu.Lock()
	w.counts[mark{pr, at}]++
	var reached chan struct{}
	if w.held[pr] == at {
		reached = w.reached[pr]
	}
	if reached != nil && w.counts[mark{pr, at}] == 1 {
		close(reached)
	}
	w.mu.Unlock()
	if reached == nil {
		return
	}
	select {
	case <-w.released:
	case <-r.Context().Done():
	}
}

func (w *world) count(pr int, at stage) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.counts[mark{pr, at}]
}

func (w *world) most() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.peak
}

var number = regexp.MustCompile(`"number": ?(\d+)`)

func (w *world) model(rw http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	found := number.FindSubmatch(body)
	if err != nil || found == nil {
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	pr, _ := strconv.Atoi(string(found[1]))
	w.mu.Lock()
	w.running++
	w.peak = max(w.peak, w.running)
	w.mu.Unlock()
	w.arrive(r, pr, answering)
	w.mu.Lock()
	w.running--
	w.mu.Unlock()
}

func (w *world) comment(rw http.ResponseWriter, r *http.Request) {
	pr, err := strconv.Atoi(r.PathValue("pr"))
	if err != nil {
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	w.arrive(r, pr, publishing)
	rw.WriteHeader(http.StatusCreated)
	_, _ = fmt.Fprintf(rw, `{"id":%d}`, 900+pr)
}

// traces는 실행 기록의 루트 span을 작업 키로 센다. 관문의 span에는 작업 키가 없다.
func (w *world) traces(rw http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	var batch collector.ExportTraceServiceRequest
	if err != nil || proto.Unmarshal(body, &batch) != nil {
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	for _, resource := range batch.ResourceSpans {
		for _, scope := range resource.ScopeSpans {
			for _, s := range scope.Spans {
				for _, a := range s.Attributes {
					_, delivery, ok := strings.Cut(a.Value.GetStringValue(), ":d-")
					if len(s.ParentSpanId) > 0 || a.Key != "bot.task_key" || !ok {
						continue
					}
					if pr, err := strconv.Atoi(delivery); err == nil {
						w.arrive(r, pr, recording)
					}
				}
			}
		}
	}
}
