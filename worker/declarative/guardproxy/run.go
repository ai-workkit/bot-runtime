package guardproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
)

// 측정값이 아닌 설계 값이다.
const (
	startWait = 10 * time.Second
	stopWait  = 5 * time.Second // SIGTERM 뒤 SIGKILL까지. 프록시는 처리 중인 호출을 버리고 바로 끝난다
)

const (
	queryPath = "/v1/queries/"
	runPrefix = "q-" // 실행별 디렉터리의 이름
)

// Launcher는 온톨로지 저장된 질의를 부르는 프록시를 실행마다 하나씩 띄운다. 토큰이 실행마다 달라 함께 쓰지 못한다.
type Launcher struct {
	path, dir string
	config    map[string]any // tools와 upstreams는 띄울 때 바꾼다
	upstreams map[string]map[string]any
	tools     []map[string]any
}

// NewLauncher의 path는 bot-guard 실행 파일, config는 질의 도구를 적은 프록시 설정(예시: examples/proxy/ontology-queries.toml),
// dir은 실행별 토큰과 소켓을 두는 디렉터리의 절대 경로다. 유닉스 소켓의 경로 길이에 한도가 있어 dir은 짧아야 한다.
func NewLauncher(path, config, dir string) (*Launcher, error) {
	if !filepath.IsAbs(path) || !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("guardproxy: 실행 파일과 디렉터리는 절대 경로여야 함: %q, %q", path, dir)
	}
	data, err := os.ReadFile(config)
	if err != nil {
		return nil, fmt.Errorf("guardproxy: %w", err)
	}
	l := &Launcher{path: path, dir: dir}
	var c struct {
		Upstreams map[string]map[string]any `toml:"upstreams"`
		Tools     []map[string]any          `toml:"tools"`
	}
	if toml.Unmarshal(data, &l.config) != nil || toml.Unmarshal(data, &c) != nil {
		// 원문을 오류에 넣지 않는다. 잘못 적은 토큰이 로그에 남는다
		return nil, fmt.Errorf("guardproxy: 프록시 설정이 아님: %s", filepath.Base(config))
	}
	if len(c.Upstreams) != 1 { // 토큰을 온톨로지 밖의 상류에 보내지 않는다
		return nil, fmt.Errorf("guardproxy: 질의 프록시의 상류는 하나여야 함: %d개", len(c.Upstreams))
	}
	l.upstreams, l.tools = c.Upstreams, c.Tools
	return l, nil
}

// Own은 dir을 이 프로세스만 쓰게 하고, 앞서 죽은 워커가 남긴 토큰 파일을 지운다. 작업을 받기 전에 한 번 부른다.
// 다른 워커가 쓰는 dir이면 오류다. 그 워커가 쓰는 중인 토큰을 지우지 않는다.
func (l *Launcher) Own() (release func() error, err error) {
	lock, err := os.OpenFile(filepath.Join(l.dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("guardproxy: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { // 프로세스가 죽으면 커널이 푼다
		return nil, errors.Join(fmt.Errorf("guardproxy: 다른 워커가 쓰는 디렉터리 %s: %w", l.dir, err), lock.Close())
	}
	left, err := filepath.Glob(filepath.Join(l.dir, runPrefix+"*"))
	for _, dir := range left {
		err = errors.Join(err, os.RemoveAll(dir))
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("guardproxy: 남은 토큰을 지우지 못함: %w", err), lock.Close())
	}
	return lock.Close, nil
}

// Check는 설정의 tool이 온톨로지 질의 query를 부르는지 본다.
func (l *Launcher) Check(tool, query string) error {
	at := slices.IndexFunc(l.tools, func(t map[string]any) bool { return t["name"] == tool })
	if at < 0 {
		return fmt.Errorf("guardproxy: 질의 프록시의 설정에 도구 %s가 없음", tool)
	}
	path, _ := l.tools[at]["path"].(string)
	if path, _, _ = strings.Cut(path, "?"); path != queryPath+query {
		return fmt.Errorf("guardproxy: 질의 프록시의 도구 %s가 질의 %s를 부르지 않음", tool, query)
	}
	return nil
}

// Start는 tools만 있는 프록시를 token으로 띄운다. 토큰은 실행별 디렉터리의 파일로만 넘긴다.
// stop은 프록시를 끝내고 디렉터리를 지운다. Start가 성공하면 반드시 불러야 한다.
func (l *Launcher) Start(ctx context.Context, tools []string, token string) (_ *Client, stop func() error, err error) {
	return l.start(ctx, func(dir string) (map[string]any, error) {
		tokenFile := filepath.Join(dir, "token")
		return l.configFor(tools, tokenFile), os.WriteFile(tokenFile, []byte(token), 0o600)
	})
}

// start는 실행별 디렉터리를 만들고 configure가 준 설정으로 프록시를 띄운다.
func (l *Launcher) start(ctx context.Context, configure func(dir string) (map[string]any, error)) (_ *Client, stop func() error, err error) {
	dir, err := os.MkdirTemp(l.dir, runPrefix) // 권한은 0700이라 다른 사용자가 소켓에도 닿지 못한다
	if err != nil {
		return nil, nil, fmt.Errorf("guardproxy: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	var exited chan struct{} // 띄우기 전에는 nil
	end := func() error {
		cancel()
		if exited != nil {
			<-exited
		}
		return os.RemoveAll(dir)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, end())
		}
	}()

	configFile, socket := filepath.Join(dir, "proxy.toml"), filepath.Join(dir, "s")
	config, err := configure(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("guardproxy: %w", err)
	}
	data, err := toml.Marshal(config)
	if err != nil {
		return nil, nil, fmt.Errorf("guardproxy: %w", err)
	}
	if err := os.WriteFile(configFile, data, 0o600); err != nil {
		return nil, nil, fmt.Errorf("guardproxy: %w", err)
	}
	client, err := New(socket)
	if err != nil {
		return nil, nil, err
	}

	cmd := exec.CommandContext(ctx, l.path, "proxy", "--config", configFile, "--listen", socket)
	cmd.Env = []string{} // nil이면 워커의 환경 변수를 물려준다
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = stopWait
	first := &firstLine{line: make(chan string, 1)}
	cmd.Stderr = first
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("guardproxy: 프록시를 띄우지 못함: %w", err)
	}
	exited = make(chan struct{})
	go func() {
		defer close(exited)
		_ = cmd.Wait() // 도중에 죽으면 다음 도구 호출이 연결 실패로 끝난다
	}()
	select {
	case line := <-first.line:
		err = ready(line)
	case <-exited:
		select {
		case line := <-first.line:
			err = ready(line)
		default:
			err = errors.New("guardproxy: 프록시가 시작하지 못하고 끝남")
		}
	case <-time.After(startWait):
		err = fmt.Errorf("guardproxy: 프록시가 %s 안에 뜨지 않음", startWait)
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		return nil, nil, err
	}
	return client, end, nil
}

// ready는 프록시의 첫 줄이 준비를 알리는 줄이면 nil이다. 거부면 코드만 옮기고 뒤의 설명은 옮기지 않는다.
func ready(line string) error {
	if strings.HasPrefix(line, "bot-guard: proxy: listening ") {
		return nil
	}
	code := "알 수 없는 출력"
	if rest, ok := strings.CutPrefix(line, "bot-guard: refused: "); ok {
		code, _, _ = strings.Cut(rest, ":")
	}
	return fmt.Errorf("guardproxy: 프록시가 시작하지 않음: %s", code)
}

// configFor는 tools만 남기고 토큰 파일을 채운 설정이다. 설정에 적힌 token_file은 쓰지 않는다.
func (l *Launcher) configFor(tools []string, tokenFile string) map[string]any {
	config, upstreams, kept := maps.Clone(l.config), map[string]any{}, []map[string]any{}
	for name, upstream := range l.upstreams {
		upstream = maps.Clone(upstream)
		upstream["token_file"] = tokenFile
		upstreams[name] = upstream
	}
	for _, t := range l.tools {
		if name, ok := t["name"].(string); ok && slices.Contains(tools, name) {
			kept = append(kept, t)
		}
	}
	config["upstreams"], config["tools"] = upstreams, kept
	return config
}

// firstLine은 첫 줄만 넘기고 나머지는 버린다. 도구 호출은 워커의 실행 기록에 남는다.
type firstLine struct {
	buf  bytes.Buffer
	line chan string // 버퍼 1
	sent bool
}

func (f *firstLine) Write(p []byte) (int, error) {
	if f.sent {
		return len(p), nil
	}
	f.buf.Write(p)
	if line, _, ok := strings.Cut(f.buf.String(), "\n"); ok {
		f.line <- line
		f.sent = true
	}
	return len(p), nil
}
