package main

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/ai-workkit/bot-runtime/botdef"
	"github.com/ai-workkit/bot-runtime/internal/oidcbearer"
)

// refRE는 job_workflow_ref의 @ 뒤다. 형식을 보지 않으면 이름에 @가 든 다른 파일이 정의의 워크플로로 통과한다.
var refRE = regexp.MustCompile(`^(refs/.+|[0-9a-f]{40})$`)

// newAuthenticator는 GitHub Actions의 토큰에서 봇 id를 정하는 함수를 돌려준다. repositories는 봇의 워크플로를 부를 수 있는 저장소다.
// repository는 부른 저장소라 봇을 가리지 못한다. 봇은 실제로 도는 워크플로 파일인 job_workflow_ref로 정한다.
func newAuthenticator(ctx context.Context, client *http.Client, issuer, audience, botsDir string, repositories []string) (func(*http.Request) (string, error), error) {
	verify, err := oidcbearer.New(ctx, client, issuer, audience)
	if err != nil {
		return nil, err
	}
	return func(r *http.Request) (string, error) {
		token, err := verify(r)
		if err != nil {
			return "", err
		}
		var claims struct {
			Repository     string `json:"repository"`
			JobWorkflowRef string `json:"job_workflow_ref"`
		}
		if err := token.Claims(&claims); err != nil {
			return "", fmt.Errorf("클레임: %w", err)
		}
		if !slices.Contains(repositories, claims.Repository) {
			return "", fmt.Errorf("허용하지 않은 저장소: %q", claims.Repository)
		}
		return botOf(botsDir, claims.JobWorkflowRef)
	}, nil
}

// botOf는 jobWorkflowRef의 워크플로로 도는 켜진 봇의 id다. 부를 때마다 정의를 다시 읽어 봇을 끄면 다음 요청부터 거부한다.
func botOf(botsDir, jobWorkflowRef string) (string, error) {
	defs, _, err := botdef.Lint(botsDir)
	if err != nil {
		return "", err
	}
	var ids []string
	for _, d := range defs {
		if !d.Enabled || d.External == nil { // workflow는 runs_on이 github_actions인 정의에만 있다
			continue
		}
		if ref, ok := strings.CutPrefix(jobWorkflowRef, d.External.Workflow+"@"); ok && refRE.MatchString(ref) {
			ids = append(ids, d.ID)
		}
	}
	if len(ids) != 1 {
		return "", fmt.Errorf("워크플로 %q로 도는 켜진 봇이 하나가 아님: %v", jobWorkflowRef, ids)
	}
	return ids[0], nil
}
