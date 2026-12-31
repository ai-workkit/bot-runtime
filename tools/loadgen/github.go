package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ai-workkit/bot-runtime/gateway"
	"github.com/ai-workkit/bot-runtime/inbox"
	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
)

const githubTimeout = 10 * time.Second // GitHub이 웹훅을 끊는 시간

var errSignature = errors.New("관문이 서명을 거부함. -dir의 gateway.env로 띄웠는지 확인")

// github은 서명한 웹훅을 관문에 보낸다. 연결마다 클라이언트를 따로 두어 함께 보내는 수만큼 연결을 열고 다시 쓴다.
type github struct {
	secret []byte
	idle   chan *signedhttp.Endpoint
}

func newGitHub(address string, secret []byte, conns int) (*github, error) {
	g := &github{secret: secret, idle: make(chan *signedhttp.Endpoint, conns)}
	for range conns {
		endpoint, err := signedhttp.NewEndpoint(signedhttp.Config{URL: address}, "webhooks/github")
		if err != nil {
			return nil, err
		}
		g.idle <- endpoint
	}
	return g, nil
}

// post는 관문의 답을 돌려준다. 202가 아니면 오류다.
func (g *github) post(ctx context.Context, event, delivery string, body []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, githubTimeout)
	defer cancel()
	endpoint := <-g.idle
	defer func() { g.idle <- endpoint }()
	status, reply, err := endpoint.Post(ctx, body, func(r *http.Request) {
		r.Header.Set("X-GitHub-Event", event)
		r.Header.Set("X-GitHub-Delivery", delivery)
		r.Header.Set("X-Hub-Signature-256", gateway.Sign(g.secret, body))
	})
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(reply))
	switch status {
	case http.StatusAccepted:
		return text, nil
	case http.StatusUnauthorized:
		return "", errSignature
	}
	return "", fmt.Errorf("HTTP %d: %s", status, text)
}

// send는 inbox에 들어갔거나 이미 있다는 답만 ack로 본다. 허용 목록 밖의 저장소도 202라 상태 코드만으로는 알 수 없다.
func (g *github) send(ctx context.Context, delivery string, body []byte) error {
	reply, err := g.post(ctx, "pull_request", delivery, body)
	if err != nil {
		return err
	}
	if reply != string(inbox.Stored) && reply != string(inbox.Duplicate) {
		return fmt.Errorf("저장하지 않음: %s", reply)
	}
	return nil
}

// ready는 관문이 ping에 답할 때까지 기다린다. ping은 inbox에 남지 않는다.
func (g *github) ready(ctx context.Context) error {
	for {
		_, err := g.post(ctx, "ping", "loadgen-ping", []byte(`{"zen":"loadgen"}`))
		if err == nil || errors.Is(err, errSignature) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("관문이 답하지 않음: %w", err)
		case <-time.After(200 * time.Millisecond):
		}
	}
}
