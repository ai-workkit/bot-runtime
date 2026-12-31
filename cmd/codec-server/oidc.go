package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/ai-workkit/bot-runtime/codec"
	"github.com/ai-workkit/bot-runtime/internal/oidcbearer"
)

// newAuthenticator는 토큰을 직접 확인하고 허용한 그룹이 있는지 보는 함수를 돌려준다.
func newAuthenticator(ctx context.Context, issuer, audience string, groups []string) (func(*http.Request) (string, error), error) {
	verify, err := oidcbearer.New(ctx, &http.Client{Timeout: oidcbearer.Timeout}, issuer, audience)
	if err != nil {
		return nil, err
	}
	return func(r *http.Request) (string, error) {
		token, err := verify(r)
		if err != nil {
			return "", err
		}
		var claims struct {
			Groups []string `json:"groups"`
		}
		if err := token.Claims(&claims); err != nil {
			return token.Subject, fmt.Errorf("%w: groups 클레임이 문자열 목록이 아님", codec.ErrForbidden)
		}
		if !slices.ContainsFunc(claims.Groups, func(g string) bool { return slices.Contains(groups, g) }) {
			return token.Subject, fmt.Errorf("%w: 허용한 그룹이 없음", codec.ErrForbidden)
		}
		return token.Subject, nil
	}, nil
}
