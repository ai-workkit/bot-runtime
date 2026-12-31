// Package signedhttp는 사내 서비스에 bot-approval의 reqauth로 서명한 POST를 보낸다.
// 외부로 나가지 않아 netout을 쓰지 않는다. 클라이언트를 밖에 내주지 않고 설정한 주소로만 보낸다.
package signedhttp

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/ai-workkit/bot-approval/reqauth"
)

const maxAnswer = 64 << 10

// Config는 서비스 하나의 접속 정보다.
type Config struct {
	URL       string // https. 루프백 주소만 http 허용
	Key       reqauth.Key
	Roots     *x509.CertPool    // nil이면 시스템 인증서
	Transport http.RoundTripper // nil이면 프록시 없이 Roots로 인증서를 확인한다. 테스트가 가짜 서비스를 넣는다
}

// Client는 정한 주소와 경로 하나로만 보낸다.
type Client struct {
	url    string
	caller string
	key    reqauth.Key
	client *http.Client
}

// New는 주소와 키를 확인한다. caller는 상대 서비스가 아는 이 프로세스의 이름이고 path는 주소 뒤에 붙일 경로다.
func New(c Config, caller, path string) (*Client, error) {
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("주소는 사용자 정보와 질의가 없는 절대 URL이어야 함")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname())) {
		return nil, errors.New("주소는 https여야 함(http는 루프백만)")
	}
	if c.Key == (reqauth.Key{}) {
		return nil, errors.New("요청 키가 없음")
	}
	if c.Transport == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		transport.TLSClientConfig = &tls.Config{RootCAs: c.Roots, MinVersion: tls.VersionTLS12}
		c.Transport = transport
	}
	return &Client{
		url: u.JoinPath(path).String(), caller: caller, key: c.Key,
		client: &http.Client{
			Transport: c.Transport,
			// 리다이렉트를 따라가면 서명한 요청이 다른 주소로 간다.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// Post는 JSON 본문을 바이트 그대로 보내고 상태 코드와 응답 본문을 돌려준다. 64KiB를 넘는 응답은 잘린다.
func (c *Client) Post(ctx context.Context, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	reqauth.Sign(req, body, c.caller, c.key, time.Now())
	res, err := c.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close() //nolint:errcheck // 읽기 전용
	answer, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	return res.StatusCode, answer, err
}

// Roots는 PEM 파일의 인증서만 믿는 목록을 만든다.
func Roots(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s에 인증서가 없음", path)
	}
	return roots, nil
}
