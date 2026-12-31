// budget-api는 GitHub Actions처럼 공용 워커 밖에서 모델을 부르는 봇이 예산을 예약하고 정산하는 서버다.
// 설정은 환경 변수로 받는다(docs/design/tasks/rt-budget.md 「cmd/budget-api」).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/internal/oidcbearer"
	"github.com/ai-workkit/bot-runtime/netout"
	"github.com/ai-workkit/bot-runtime/workflow"
)

const (
	headerTimeout   = 5 * time.Second
	requestTimeout  = 10 * time.Second
	shutdownTimeout = 10 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Getenv, netout.New, os.Stderr)
	stop()
	os.Exit(code)
}

// run은 ctx가 끝날 때까지 요청을 처리하고 종료 코드를 돌려준다. external은 발급자에 연결할 클라이언트를 만든다.
func run(ctx context.Context, getenv func(string) string, external func(endpoints ...string) (*http.Client, error), stderr io.Writer) int {
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	s, missing := loadSettings(getenv)
	if len(missing) > 0 {
		log.Error("필수 환경 변수가 비어 있음", "missing", missing)
		return 2
	}
	if err := serve(ctx, log, s, external); err != nil {
		log.Error("budget-api 종료", "err", err.Error())
		return 1
	}
	return 0
}

type settings struct {
	listen, passwordFile, budgetFile, botsDir, issuer, audience, repositories string
}

func loadSettings(getenv func(string) string) (s settings, missing []string) {
	required := func(key string) string {
		value := strings.TrimSpace(getenv(key))
		if value == "" {
			missing = append(missing, key)
		}
		return value
	}
	s = settings{
		listen:       required("BUDGET_API_LISTEN_ADDRESS"),
		passwordFile: required("BUDGET_API_DATABASE_PASSWORD_FILE"),
		budgetFile:   required("BUDGET_API_BUDGET_FILE"),
		botsDir:      required("BOTS_DIR"),
		issuer:       required("BUDGET_API_OIDC_ISSUER_URL"),
		audience:     required("BUDGET_API_OIDC_AUDIENCE"),
		repositories: required("BUDGET_API_REPOSITORIES"),
	}
	return s, missing
}

var repositoryRE = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

func splitRepositories(value string) ([]string, error) {
	var repositories []string
	for r := range strings.SplitSeq(value, ",") {
		if r = strings.TrimSpace(r); !repositoryRE.MatchString(r) {
			return nil, fmt.Errorf("BUDGET_API_REPOSITORIES의 %q가 소유자/저장소 형식이 아님", r)
		}
		repositories = append(repositories, r)
	}
	return repositories, nil
}

// readPassword는 파일의 비밀번호를 읽는다. 앞뒤 공백은 뺀다.
func readPassword(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	password := strings.TrimSpace(string(data))
	if password == "" {
		return "", fmt.Errorf("%s 파일이 비어 있음", path)
	}
	return password, nil
}

func serve(ctx context.Context, log *slog.Logger, s settings, external func(endpoints ...string) (*http.Client, error)) error {
	repositories, repositoriesErr := splitRepositories(s.repositories)
	password, passwordErr := readPassword(s.passwordFile)
	config, configErr := budget.ReadConfig(s.budgetFile)
	client, clientErr := external(s.issuer)
	if err := errors.Join(repositoriesErr, passwordErr, configErr, clientErr); err != nil {
		return err
	}
	client.Timeout = oidcbearer.Timeout
	authenticate, err := newAuthenticator(ctx, client, s.issuer, s.audience, s.botsDir, repositories)
	if err != nil {
		return err
	}
	// 나머지 접속 정보는 pgx가 PGHOST 같은 libpq 환경 변수에서 읽는다.
	daily, err := budget.OpenDaily(ctx, "postgres://?password="+url.QueryEscape(password), config, workflow.Definitions{Dir: s.botsDir}.Budget)
	if err != nil {
		return err
	}
	defer daily.Close()

	mux := http.NewServeMux()
	mux.Handle("/", budget.NewAPI(daily, authenticate, log))
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: headerTimeout,
		ReadTimeout:       requestTimeout,
		WriteTimeout:      requestTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelError),
	}
	listener, err := net.Listen("tcp", s.listen)
	if err != nil {
		return err
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	log.Info("수신 시작", "address", listener.Addr().String(), "repositories", repositories)

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return server.Shutdown(shutdownCtx)
}
