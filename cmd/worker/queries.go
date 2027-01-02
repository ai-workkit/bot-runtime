package main

import (
	"fmt"
	"os"

	"go.temporal.io/sdk/client"

	"github.com/ai-workkit/bot-runtime/querytoken"
	"github.com/ai-workkit/bot-runtime/worker/declarative"
	"github.com/ai-workkit/bot-runtime/worker/declarative/guardproxy"
)

// 온톨로지 저장된 질의를 부르는 데 쓰는 환경 변수. 모두 비면 질의를 쓰는 정의로 시작하지 않는다.
const (
	queryGuard  = "WORKER_QUERY_GUARD"  // bot-guard 실행 파일
	queryConfig = "WORKER_QUERY_CONFIG" // 질의 프록시의 설정
	queryDir    = "WORKER_QUERY_DIR"    // 실행별 토큰 파일과 소켓을 두는 디렉터리. 워커마다 따로 준다
)

// storedQueries는 실행마다 질의 프록시를 띄우는 설정이다. 셋 가운데 하나라도 있으면 모두 있어야 한다.
// release는 작업이 모두 끝난 뒤에 부른다.
func storedQueries(getenv func(string) string, c client.Client) (_ *declarative.Queries, release func(), err error) {
	if getenv(queryGuard) == "" && getenv(queryConfig) == "" && getenv(queryDir) == "" {
		return nil, func() {}, nil
	}
	values, err := require(getenv, queryGuard, queryConfig, queryDir)
	if err != nil {
		return nil, nil, err
	}
	launcher, err := guardproxy.NewLauncher(values[0], values[1], values[2])
	if err != nil {
		return nil, nil, err
	}
	unlock, err := launcher.Own()
	if err != nil {
		return nil, nil, err
	}
	return &declarative.Queries{Proxy: launcher, Token: querytoken.Ask(c)}, func() {
		if err := unlock(); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "worker:", err)
		}
	}, nil
}
