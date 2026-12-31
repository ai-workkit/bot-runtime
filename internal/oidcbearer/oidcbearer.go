// Package oidcbearer는 Authorization: Bearer로 받은 OIDC 토큰을 확인한다.
package oidcbearer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// Timeout은 발급자의 설정과 공개 키를 받는 요청 하나의 상한이다. client에 이보다 길지 않은 Timeout을 둔다.
// 없으면 답하지 않는 발급자를 기다리는 동안 새 키의 토큰을 모두 확인하지 못한다.
const Timeout = 5 * time.Second

// New는 client로 발급자의 설정을 읽고, 토큰의 서명과 발급자, 대상, 만료를 확인하는 함수를 돌려준다.
// 나머지 클레임은 부르는 쪽이 확인한다. 프록시가 붙인 사용자 헤더는 보지 않는다.
func New(ctx context.Context, client *http.Client, issuer, audience string) (func(*http.Request) (*oidc.IDToken, error), error) {
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), issuer)
	if err != nil {
		return nil, fmt.Errorf("토큰 발급자 조회: %w", err)
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: audience})
	return func(r *http.Request) (*oidc.IDToken, error) {
		scheme, raw, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") || raw == "" {
			return nil, errors.New("토큰 없음")
		}
		return verifier.Verify(r.Context(), raw)
	}, nil
}
