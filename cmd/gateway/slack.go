package main

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"

	"github.com/ai-workkit/bot-approval/reqauth"

	"github.com/ai-workkit/bot-runtime/gateway"
	"github.com/ai-workkit/bot-runtime/gateway/slack"
	"github.com/ai-workkit/bot-runtime/gateway/slack/approvalgate"
	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/netout"
)

const (
	slackTokenFiles    = "GATEWAY_SLACK_APP_TOKEN_FILES"
	slackRecordActions = "GATEWAY_SLACK_RECORD_ACTIONS"
	approvalURL        = "GATEWAY_APPROVAL_URL"
	approvalKeyFile    = "GATEWAY_APPROVAL_KEY_FILE"
	approvalCAFile     = "GATEWAY_APPROVAL_CA_FILE"
)

type slackApp struct {
	*slack.App
	file string // 앱 id는 연결한 뒤에 알 수 있어 로그에서 앱을 가르는 이름으로 쓴다
}

// slackApps는 앱 수준 토큰 파일마다 앱 하나를 만든다. 목록이 비면 Slack을 받지 않는다.
func slackApps(approval *approvalgate.Config) ([]slackApp, error) {
	files := splitList(os.Getenv(slackTokenFiles))
	if len(files) == 0 {
		return nil, nil
	}
	client, err := netout.New(slack.OpenURL)
	if err != nil {
		return nil, err
	}
	interactive, err := slackInteractive(approval)
	if err != nil {
		return nil, err
	}
	var apps []slackApp
	for _, file := range files {
		token, err := readSecret(file)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", slackTokenFiles, err)
		}
		app, err := slack.New(token, client)
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", slackTokenFiles, file, err)
		}
		app.Interactive = interactive
		apps = append(apps, slackApp{app, file})
	}
	return apps, nil
}

// approvalGate는 승인 게이트 설정을 읽는다. 하나라도 있으면 주소와 키가 모두 있어야 하고, 모두 비면 nil이다.
func approvalGate() (*approvalgate.Config, *approvalgate.Documents, error) {
	address := os.Getenv(approvalURL)
	if cmp.Or(address, os.Getenv(approvalKeyFile), os.Getenv(approvalCAFile)) == "" {
		return nil, nil, nil
	}
	secret, err := secretFile(approvalKeyFile)
	if err != nil {
		return nil, nil, err
	}
	key, err := reqauth.ParseKey(string(secret))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", approvalKeyFile, err)
	}
	config := &approvalgate.Config{URL: address, Key: key}
	if path := os.Getenv(approvalCAFile); path != "" {
		if config.Roots, err = signedhttp.Roots(path); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", approvalCAFile, err)
		}
	}
	documents, err := approvalgate.NewDocuments(*config)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", approvalURL, err)
	}
	return config, documents, nil
}

// slackInteractive는 버튼 설정을 읽는다. approval이 nil이면 승인 버튼을 받지 않는다.
func slackInteractive(approval *approvalgate.Config) (slack.Interactive, error) {
	interactive, err := slack.NewInteractive(approval, splitList(os.Getenv(slackRecordActions)))
	if err != nil {
		return slack.Interactive{}, fmt.Errorf("%s, %s: %w", approvalURL, slackRecordActions, err)
	}
	return interactive, nil
}

// startSlack은 앱마다 수신을 시작한다. 돌려준 함수는 수신을 멈추고 저장하던 이벤트를 기다린다.
func startSlack(ctx context.Context, store gateway.Store, log *slog.Logger, apps []slackApp) func() {
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	for _, app := range apps {
		running.Go(func() { app.Run(ctx, store, log.With("token_file", app.file)) })
	}
	return func() {
		cancel()
		running.Wait()
	}
}
