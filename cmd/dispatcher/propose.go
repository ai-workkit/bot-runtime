package main

import (
	"cmp"
	"fmt"
	"os"

	"go.temporal.io/sdk/client"

	"github.com/ai-workkit/bot-runtime/codec"
	"github.com/ai-workkit/bot-runtime/dispatch"
	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/propose"
	"github.com/ai-workkit/bot-runtime/registry"
	"github.com/ai-workkit/bot-runtime/wltoken"
)

// 제안을 내는 데 쓰는 환경 변수. 모두 비면 제안을 받지 않는다.
const (
	ontologyURL    = "DISPATCHER_ONTOLOGY_URL"
	ontologyCAFile = "DISPATCHER_ONTOLOGY_CA_FILE" // 비면 시스템 인증서
	signingKeyFile = "DISPATCHER_WLTOKEN_KEY_FILE"
)

// ontology는 온톨로지 주소와 토큰 서명 키를 읽는다. 하나라도 있으면 둘 다 있어야 하고, 모두 비면 비어 있는 값이다.
func ontology(getenv func(string) string) (signedhttp.Config, *wltoken.Signer, error) {
	config := signedhttp.Config{URL: getenv(ontologyURL)}
	keyFile, caFile := getenv(signingKeyFile), getenv(ontologyCAFile)
	if cmp.Or(config.URL, keyFile, caFile) == "" {
		return config, nil, nil
	}
	if config.URL == "" {
		return config, nil, fmt.Errorf("%s가 없음", ontologyURL)
	}
	key, err := os.ReadFile(keyFile)
	if err != nil {
		return config, nil, fmt.Errorf("%s: %w", signingKeyFile, err)
	}
	known, err := registry.Load()
	if err != nil {
		return config, nil, err
	}
	signer, err := wltoken.NewSigner(key, known)
	if err != nil {
		return config, nil, fmt.Errorf("%s: %w", signingKeyFile, err)
	}
	if caFile != "" {
		if config.Roots, err = signedhttp.Roots(caFile); err != nil {
			return config, nil, fmt.Errorf("%s: %w", ontologyCAFile, err)
		}
	}
	return config, signer, nil
}

// submitter는 제안을 내는 활동이다. 설정이 없으면 부른 실행이 바로 실패하는 활동을 돌려준다.
func submitter(getenv func(string) string, c client.Client, payloads *codec.Codec, defs *definitions, blocks *dispatch.Blocks) (*propose.Submitter, error) {
	config, signer, err := ontology(getenv)
	if err != nil {
		return nil, err
	}
	if signer == nil {
		return &propose.Submitter{}, nil
	}
	return propose.New(propose.Config{
		Ontology: config, Signer: signer, History: c, Payloads: payloads.DataConverter(), Index: defs.current, Approval: blocks.CheckApproval,
	})
}
