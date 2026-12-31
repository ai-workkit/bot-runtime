//go:build integration

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/deploy-check/job"
	"github.com/ai-workkit/deploy-check/run"
	"github.com/ai-workkit/deploy-check/targets"

	"github.com/ai-workkit/bot-runtime/event"
	"github.com/ai-workkit/bot-runtime/handler/deployverify"
)

// configRepository는 가짜 설정 저장소다. 커밋 sha의 첫 글자가 버전을 정한다.
type configRepository struct{}

func (configRepository) ReadFile(_ context.Context, _, _, sha string) ([]byte, error) {
	return fmt.Appendf(nil, "images:\n- {name: ghcr.io/example/demo, newTag: %c}\n", sha[0]), nil
}

// fakeJobs는 버전 b는 통과, c는 실패로 끝내고 d는 ctx가 끝날 때까지 붙잡는다.
type fakeJobs struct{}

func (fakeJobs) Run(ctx context.Context, c job.Config) (run.Result, error) {
	now := time.Now().UTC()
	r := run.Result{SchemaVersion: 1, RunID: c.RunID, Service: c.Service, Target: c.Target, TargetVersion: c.TargetVersion,
		StartedAt: now, FinishedAt: now, VersionChecked: true, ExpectedSource: "rule", SuiteDigest: "sha256:" + strings.Repeat("0", 64)}
	switch c.TargetVersion {
	case "b":
		r.Verdict = run.Pass
	case "c":
		r.Verdict = run.Fail
	default:
		<-ctx.Done()
		return run.Result{SchemaVersion: 1, RunID: c.RunID, Service: c.Service, Target: c.Target, TargetVersion: c.TargetVersion,
			StartedAt: now, FinishedAt: time.Now().UTC(), Verdict: run.Undecidable, Reason: run.Cancelled}, nil
	}
	return r, nil
}

// 관문의 웹훅 수신은 inbox에 넣는 것으로, Kubernetes Job은 fakeJobs로 대신한다. bots/의 정의는 꺼진 채로 둔다.
func TestDeployVerify_PushToRecord(t *testing.T) {
	s := newStack(t)
	// 처리기는 상한 1분 전에 멈추므로 끝나지 않는 확인은 3초 뒤에 판정 불가가 된다.
	edit(t, s.bots+"/deploy-verify/bot.yaml", "timeout: 15m", "timeout: 63s")
	rules, err := targets.Load("../../handler/deployverify/testdata/rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s.handlers["deploy-verify"], err = deployverify.New(deployverify.Config{Rules: rules, Files: configRepository{}, Jobs: fakeJobs{},
		Image: "deploy-check:ci", Namespace: "deploy-check"})
	if err != nil {
		t.Fatal(err)
	}
	s.start(t)
	for _, after := range []string{"b", "c", "d"} {
		s.put(t, event.Received{Source: event.SourceGitHub, Tenant: "example-org", Type: "push", DedupeKey: "d-" + after,
			Body: fmt.Appendf(nil, `{"ref":"refs/heads/main","repository":{"full_name":%q},"before":%q,"after":%q,"created":false,"deleted":false,"forced":false,`+
				`"commits":[{"modified":["apps/demo/kustomization.yaml"]}]}`, repository, strings.Repeat("a", 40), strings.Repeat(after, 40))})
	}
	waitFor(t, "배포 확인 세 번의 기록", func() bool { return len(s.langfuse.roots("deploy-verify")) == 3 })

	var got []string
	for _, r := range s.langfuse.roots("deploy-verify") {
		got = append(got, r.attrs["bot.execution_status"]+" "+r.attrs["bot.deploy_check.results"])
	}
	slices.Sort(got)
	if want := []string{"success demo@b=pass", "success demo@c=fail", "undecidable demo@d=undecidable:cancelled"}; !slices.Equal(got, want) {
		t.Errorf("기록 %q, 기대값 %q", got, want)
	}
	if slack, github := s.chat.posts(); slack != 0 || github != 0 {
		t.Errorf("Slack 글 %d건, GitHub 댓글 %d건", slack, github)
	}
}
