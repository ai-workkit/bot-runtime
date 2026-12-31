//go:build integration

package chaos

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/client"

	"github.com/ai-workkit/bot-runtime/internal/testenv"
)

// temporalCLI는 temporal 실행 파일의 경로를 담은 환경 변수다.
const temporalCLI = "CHAOS_TEMPORAL"

// temporal은 멈췄다 다시 살릴 수 있는 Temporal이다.
type temporal struct {
	options     client.Options
	stop, start func(*testing.T)
}

// newTemporal은 temporalCLI가 있으면 전용 개발 서버를 띄워 강제로 끝낸다.
// 없으면 다른 테스트와 함께 쓰는 서버라 멈출 수 없어, 앞에 둔 프록시의 연결을 끊는다.
func newTemporal(t *testing.T) *temporal {
	t.Helper()
	if cli := os.Getenv(temporalCLI); cli != "" {
		return devServer(t, cli)
	}
	o := sharedTemporal(t)
	p := &proxy{backend: o.HostPort, address: "127.0.0.1:0"}
	p.open(t)
	t.Cleanup(func() { p.cut(t) })
	o.HostPort = p.address
	return &temporal{options: o, stop: p.cut, start: p.open}
}

func sharedTemporal(t *testing.T) client.Options { return testenv.TemporalOptions(t) }

// devServer는 파일에 저장하는 개발 서버다. 다시 띄우면 앞의 이력에서 이어진다.
func devServer(t *testing.T, cli string) *temporal {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	address, file := "127.0.0.1:"+port, filepath.Join(t.TempDir(), "temporal.db")
	var cmd *exec.Cmd
	s := &temporal{
		start: func(t *testing.T) {
			t.Helper()
			cmd = exec.Command(cli, "server", "start-dev", "--ip", "127.0.0.1", "--port", port, "--db-filename", file, "--headless", "--log-level", "error")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "Temporal 시작", func() (bool, string) {
				c, err := client.DialContext(t.Context(), client.Options{HostPort: address})
				if err != nil {
					return false, err.Error()
				}
				c.Close()
				return true, ""
			})
		},
		stop: func(t *testing.T) {
			t.Helper()
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = cmd.Wait() // 강제로 끝냈으므로 늘 오류다
		},
	}
	s.start(t)
	t.Cleanup(func() { s.stop(t) })
	t.Run("네임스페이스", func(t *testing.T) {
		t.Setenv("ITEST_TEMPORAL_ADDRESS", address)
		s.options = testenv.TemporalOptions(t)
	})
	return s
}

// proxy는 backend로 가는 연결을 이어 주다가 한꺼번에 끊는다.
type proxy struct {
	backend, address string
	listener         net.Listener
	cancel           context.CancelFunc
	conns            sync.WaitGroup
}

// open은 연결을 받기 시작한다. 두 번째부터는 처음과 같은 주소다.
func (p *proxy) open(t *testing.T) {
	t.Helper()
	l, err := net.Listen("tcp", p.address)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.listener, p.address, p.cancel = l, l.Addr().String(), cancel
	p.conns.Go(func() {
		for {
			from, err := l.Accept()
			if err != nil { // 끊음
				return
			}
			p.conns.Go(func() { p.join(ctx, from) })
		}
	})
}

func (p *proxy) join(ctx context.Context, from net.Conn) {
	defer from.Close() //nolint:errcheck // 끊는 것이 목적이다
	to, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", p.backend)
	if err != nil {
		return
	}
	defer to.Close() //nolint:errcheck // 끊는 것이 목적이다
	done := make(chan struct{}, 2)
	for _, pair := range [][2]net.Conn{{to, from}, {from, to}} {
		go func() {
			_, _ = io.Copy(pair[0], pair[1])
			done <- struct{}{}
		}()
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (p *proxy) cut(*testing.T) {
	p.cancel()
	_ = p.listener.Close()
	p.conns.Wait()
}
