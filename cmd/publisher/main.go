// publisher는 publisher 큐의 게시 활동을 받는다. Slack과 GitHub의 게시 토큰을 갖고 모델을 부르지 않는다.
// 설정은 환경 변수로 받는다(README.md 「게시기」).
package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // 시간대 DB가 없는 이미지에서도 정의의 timezone을 확인한다

	"github.com/ai-workkit/bot-approval/reqauth"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/ai-workkit/bot-runtime/budget"
	"github.com/ai-workkit/bot-runtime/codec"
	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/inbox"
	"github.com/ai-workkit/bot-runtime/internal/sdkmetrics"
	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/netout"
	"github.com/ai-workkit/bot-runtime/publish"
	"github.com/ai-workkit/bot-runtime/publish/document"
	"github.com/ai-workkit/bot-runtime/publish/reply"
)

// 환경 변수. _FILE과 _FILES는 비밀값이나 설정 파일의 경로다.
const (
	temporalAddress   = "TEMPORAL_ADDRESS"
	temporalNamespace = "TEMPORAL_NAMESPACE"
	botsDir           = "BOTS_DIR"
	settingsFile      = "PUBLISHER_SETTINGS_FILE"
	databasePassword  = "PUBLISHER_DATABASE_PASSWORD_FILE"
	slackTokens       = "PUBLISHER_SLACK_TOKEN_FILES"
	githubToken       = "PUBLISHER_GITHUB_TOKEN_FILE"
	approvalKeys      = "PUBLISHER_APPROVAL_KEYS_FILE"
	approvalRoom      = "PUBLISHER_APPROVAL_CHANNEL" // 선택. 승인 카드를 올릴 방
	noticeRoom        = "PUBLISHER_NOTICE_CHANNEL"   // 선택. 예산 알림을 올릴 방
	ontologyURL       = "PUBLISHER_ONTOLOGY_URL"     // 선택. 방의 모두가 근거를 볼 수 있는지 묻고 제안의 상태를 읽는 온톨로지
	ontologyKeyFile   = "PUBLISHER_ONTOLOGY_KEY_FILE"
	ontologyCAFile    = "PUBLISHER_ONTOLOGY_CA_FILE" // 선택. 비면 시스템 인증서
	// 선택. 승인된 리뷰의 결과를 온톨로지에 남길 publisher 호출자 키. 있으면 주소와 빌드 id도 있어야 한다
	executionKeyFile = "PUBLISHER_ONTOLOGY_PUBLISHER_KEY_FILE"
	buildID          = "PUBLISHER_BUILD_ID"        // 게시기 이미지를 만든 커밋
	metricsAddress   = "PUBLISHER_METRICS_ADDRESS" // 선택. 비우면 sdkmetrics.DefaultAddress
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(context.Background(), os.Getenv, log, worker.InterruptCh()); err != nil {
		log.Error("게시기 종료", "error", err.Error())
		os.Exit(1)
	}
}

// run은 interrupt를 받을 때까지 게시한다. 정의와 설정은 시작할 때 한 번 읽는다.
func run(ctx context.Context, getenv func(string) string, log *slog.Logger, interrupt <-chan any) error {
	env, err := require(getenv, temporalAddress, temporalNamespace, codec.KeyringFileEnv, botsDir, settingsFile,
		databasePassword, slackTokens, githubToken, approvalKeys)
	if err != nil {
		return err
	}
	p, replier, err := offline(env)
	if err != nil {
		return err
	}
	if p.ApprovalRoom, err = slackRoom(getenv, approvalRoom, p, "approval"); err != nil {
		return err
	}
	if p.NoticeRoom, err = slackRoom(getenv, noticeRoom, p, "notify"); err != nil {
		return err
	}
	if p.Rooms, err = ontology(getenv); err != nil {
		return err
	}
	if p.Rooms == nil {
		log.Warn("제안의 결정을 읽지 못해 제안을 낸 실행이 실패함. " + ontologyURL + "이 비어 있음")
		log.Warn("근거가 있는 답을 방에 올리지 않고 요청자에게만 보냄. " + ontologyURL + "이 비어 있음")
	}
	if p.Decisions, err = decisions(getenv); err != nil {
		return err
	}
	if p.Executions, err = executions(getenv); err != nil {
		return err
	}
	if p.Executions == nil {
		log.Warn("승인된 리뷰의 결과를 온톨로지에 남기지 않음. " + executionKeyFile + "이 비어 있음")
	}
	if _, limited := p.Index.InterjectLimit(""); !limited {
		log.Warn("부르지 않은 글에 올리는 답을 방마다 세지 않음. 설정에 interject_rooms가 없음")
	}
	password, err := readSecret(env[databasePassword])
	if err != nil {
		return err
	}
	// 나머지 접속 정보는 pgx가 PGHOST 같은 libpq 환경 변수에서 읽는다.
	dsn := "postgres://?password=" + url.QueryEscape(password)
	events, err := inbox.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer events.Close()
	blocks, err := dispatch.OpenBlocks(ctx, dsn, log)
	if err != nil {
		return err
	}
	defer blocks.Close()
	once, err := publish.OpenOnce(ctx, dsn)
	if err != nil {
		return err
	}
	defer once.Close()
	documents, err := document.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer documents.Close()
	p.Documents = documents
	p.Inbox, p.Allow, p.Blocked, p.Once = events, blocks.CheckApproval, blocks.StartBlocked, once

	payloads, err := codec.Load(env[codec.KeyringFileEnv])
	if err != nil {
		return err
	}
	metrics, stopMetrics, err := sdkmetrics.Serve(cmp.Or(getenv(metricsAddress), sdkmetrics.DefaultAddress))
	if err != nil {
		return fmt.Errorf("%s: %w", metricsAddress, err)
	}
	defer stopMetrics()
	c, err := payloads.Dial(ctx, getenv, client.Options{HostPort: env[temporalAddress], Namespace: env[temporalNamespace], MetricsHandler: metrics})
	if err != nil {
		return err
	}
	defer c.Close()
	w := worker.New(c, publish.TaskQueue, worker.Options{
		DisableWorkflowWorker: true,
		WorkerStopTimeout:     stopTimeout, // 보내던 게시를 끝내고 기록한다
	})
	p.Register(w)
	if p.NoticeRoom == "" {
		log.Warn("예산 알림을 올리지 않음. " + noticeRoom + "이 비어 있음")
	} else {
		// 알림만 읽는다. 실행과 호출을 세는 메서드에 필요한 단가와 상한은 넘기지 않는다.
		daily, err := budget.OpenDaily(ctx, dsn, nil, nil)
		if err != nil {
			return err
		}
		defer daily.Close()
		stop := repeat(noticeEvery, log, "예산 알림", func(ctx context.Context) error { return daily.SendNotices(ctx, p.PostNotice) })
		defer stop()
	}
	defer repeat(documentCleanEvery, log, "지난 승인 문서 정리", documents.Clean)()
	replies, err := reply.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer replies.Close()
	stop := repeat(replyEvery, log, "버튼 결과 보내기", func(ctx context.Context) error { return replies.Send(ctx, replier.Post) })
	defer stop()
	return w.Run(interrupt)
}

// 측정값이 아닌 설계 값이다.
const (
	noticeEvery = time.Minute
	replyEvery  = time.Second // 누른 사람이 기다린다

	documentCleanEvery = 10 * time.Minute
	stopTimeout        = time.Minute // 멈추라는 신호를 받은 뒤 보내던 것을 끝낼 시간
)

// repeat는 work를 바로 한 번, 그 뒤 every마다 부른다. 돌려준 함수는 하던 work를 stopTimeout까지 기다리고 멈춘다.
func repeat(every time.Duration, log *slog.Logger, what string, work func(context.Context) error) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			if err := work(ctx); err != nil {
				log.Error(what+" 실패", "error", err.Error())
			}
			select {
			case <-quit:
				return
			case <-ticker.C:
			}
		}
	}()
	return func() {
		close(quit)
		defer time.AfterFunc(stopTimeout, cancel).Stop()
		<-done
		cancel()
	}
}

// offline은 파일과 환경 변수만으로 정할 수 있는 부분을 만든다.
func offline(env map[string]string) (*publish.Publisher, *publish.Replier, error) {
	defs, err := dispatch.OpenDefinitions(env[botsDir], env[settingsFile])
	if err != nil {
		return nil, nil, err
	}
	keysJSON, err := os.ReadFile(env[approvalKeys])
	if err != nil {
		return nil, nil, err
	}
	var keys map[string]string
	if err := json.Unmarshal(keysJSON, &keys); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", approvalKeys, err)
	}
	verifier, err := publish.NewVerifier(keys)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", approvalKeys, err)
	}
	external, err := netout.New(publish.SlackURL, publish.GitHubURL, reply.BaseURL)
	if err != nil {
		return nil, nil, err
	}
	github, err := tokenFile(env[githubToken], "")
	if err != nil {
		return nil, nil, err
	}
	p := &publish.Publisher{
		Index: defs.Index(), Verifier: verifier,
		Slack: map[string]*publish.Slack{}, GitHub: publish.NewGitHub(github, external),
	}
	for item := range strings.SplitSeq(env[slackTokens], ",") {
		app, path, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || p.Slack[app] != nil || app != "chat" && app != "approval" && app != "notify" {
			return nil, nil, fmt.Errorf("%s: %q는 <chat|approval|notify>=<파일> 형식이고 앱마다 하나여야 함", slackTokens, item)
		}
		token, err := tokenFile(path, "xoxb-")
		if err != nil {
			return nil, nil, err
		}
		p.Slack[app] = publish.NewSlack(token, external)
	}
	return p, publish.NewReplier(external), nil
}

var roomRE = regexp.MustCompile(`^[CG][A-Z0-9]{1,31}$`)

// slackRoom은 name의 방 id를 읽는다. 비면 빈 값이고, 있으면 app의 토큰도 있어야 한다.
func slackRoom(getenv func(string) string, name string, p *publish.Publisher, app string) (string, error) {
	room := getenv(name)
	switch {
	case room == "":
		return "", nil
	case !roomRE.MatchString(room):
		return "", fmt.Errorf("%s: Slack 방 id가 아님", name)
	case p.Slack[app] == nil:
		return "", fmt.Errorf("%s가 있으면 %s에 %s가 있어야 함", name, slackTokens, app)
	}
	return room, nil
}

// ontology는 온톨로지 설정을 읽는다. 하나라도 있으면 주소와 키가 모두 있어야 하고, 모두 비면 nil이다.
func ontology(getenv func(string) string) (*publish.Rooms, error) {
	if cmp.Or(getenv(ontologyURL), getenv(ontologyKeyFile), getenv(ontologyCAFile)) == "" {
		return nil, nil
	}
	config, err := ontologyConfig(getenv, ontologyKeyFile)
	if err != nil {
		return nil, err
	}
	rooms, err := publish.NewRooms(config)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ontologyURL, err)
	}
	return rooms, nil
}

// decisions는 같은 주소와 키로 제안의 상태를 읽는다. 주소가 비면 nil이다.
func decisions(getenv func(string) string) (*publish.Decisions, error) {
	if getenv(ontologyURL) == "" {
		return nil, nil
	}
	config, err := ontologyConfig(getenv, ontologyKeyFile)
	if err != nil {
		return nil, err
	}
	d, err := publish.NewDecisions(config)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ontologyURL, err)
	}
	return d, nil
}

// executions는 리뷰의 결과를 남길 설정을 읽는다. 키 파일이 비면 nil이다.
func executions(getenv func(string) string) (*publish.Executions, error) {
	if getenv(executionKeyFile) == "" {
		return nil, nil
	}
	config, err := ontologyConfig(getenv, executionKeyFile)
	if err != nil {
		return nil, err
	}
	e, err := publish.NewExecutions(config, getenv(buildID))
	if err != nil {
		return nil, fmt.Errorf("%s, %s: %w", ontologyURL, buildID, err)
	}
	return e, nil
}

// ontologyConfig는 keyEnv의 키로 온톨로지를 부르는 설정이다.
func ontologyConfig(getenv func(string) string, keyEnv string) (signedhttp.Config, error) {
	config := signedhttp.Config{URL: getenv(ontologyURL)}
	secret, err := readSecret(getenv(keyEnv))
	if err != nil {
		return config, fmt.Errorf("%s: %w", keyEnv, err)
	}
	if config.Key, err = reqauth.ParseKey(secret); err != nil {
		return config, fmt.Errorf("%s: %w", keyEnv, err)
	}
	if caFile := getenv(ontologyCAFile); caFile != "" {
		if config.Roots, err = signedhttp.Roots(caFile); err != nil {
			return config, fmt.Errorf("%s: %w", ontologyCAFile, err)
		}
	}
	return config, nil
}

// tokenFile은 path의 토큰을 부를 때마다 다시 읽는다. 지금 읽을 수 없거나 prefix가 다르면 오류다.
func tokenFile(path, prefix string) (publish.Token, error) {
	read := func() (string, error) {
		token, err := readSecret(path)
		if err == nil && !strings.HasPrefix(token, prefix) {
			err = fmt.Errorf("%s의 토큰이 %s로 시작하지 않음", path, prefix)
		}
		return token, err
	}
	_, err := read()
	return read, err
}

// readSecret은 파일의 비밀값을 읽는다. 앞뒤 공백은 뺀다.
func readSecret(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", fmt.Errorf("%s 파일이 비어 있음", path)
	}
	return value, nil
}

// require는 필수 환경 변수를 읽고, 빠진 이름을 한 번에 알린다.
func require(getenv func(string) string, names ...string) (map[string]string, error) {
	values := map[string]string{}
	var missing []error
	for _, name := range names {
		if values[name] = getenv(name); values[name] == "" {
			missing = append(missing, fmt.Errorf("환경 변수 %s가 없음", name))
		}
	}
	return values, errors.Join(missing...)
}
