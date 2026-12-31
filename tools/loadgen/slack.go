package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const (
	openHost   = "slack.com"
	socketHost = "wss-primary.slack.com"

	// Events API가 재전송하기 전까지 기다리는 시간. Socket Mode 문서에는 기한이 없다.
	slackTimeout = 3 * time.Second
)

// fakeSlack은 관문의 HTTPS_PROXY가 되어 Slack으로 가는 연결을 스스로 받는 Socket Mode 서버다.
// 관문은 Slack 주소를 바꿀 수 없고, 프록시와 SSL_CERT_FILE은 운영 설정이라 관문 코드를 고치지 않아도 된다.
type fakeSlack struct {
	Token   string // 관문에 줄 앱 수준 토큰. 실제 토큰은 받지 않는다
	CertPEM []byte // 관문이 믿을 일회용 인증서

	address string
	ticket  string
	stop    func()

	mu       sync.Mutex
	conns    []*websocket.Conn
	next     int
	joined   chan struct{} // 연결이 생기면 닫고 새로 만든다
	waiting  map[string]chan struct{}
	connects int
}

func startSlack(address string) (*fakeSlack, error) {
	certPEM, cert, err := selfSigned(openHost, socketHost)
	if err != nil {
		return nil, err
	}
	proxyListener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err
	}
	s := &fakeSlack{
		Token: "xapp-loadgen-" + rand.Text(), CertPEM: certPEM, address: proxyListener.Addr().String(), ticket: rand.Text(),
		joined: make(chan struct{}), waiting: map[string]chan struct{}{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+openHost+"/api/apps.connections.open", s.open)
	mux.HandleFunc("GET "+socketHost+"/link/", s.link)
	ctx, cancel := context.WithCancel(context.Background())
	tunnels := &tunnelListener{conns: make(chan net.Conn), closed: make(chan struct{}), addr: proxyListener.Addr()}
	quiet := log.New(io.Discard, "", 0) // 관문이 끊은 연결의 TLS 오류
	inner := &http.Server{Handler: mux, ErrorLog: quiet, BaseContext: func(net.Listener) context.Context { return ctx }}
	proxy := &http.Server{Handler: http.HandlerFunc(tunnels.connect), ErrorLog: quiet}
	var serving sync.WaitGroup
	serving.Go(func() {
		// WebSocket은 HTTP/1.1로만 연다.
		_ = inner.Serve(tls.NewListener(tunnels, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}}))
	})
	serving.Go(func() { _ = proxy.Serve(proxyListener) })
	s.stop = func() {
		cancel()
		_ = proxy.Close()
		_ = inner.Close()
		serving.Wait()
	}
	return s, nil
}

func (s *fakeSlack) open(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+s.Token {
		_, _ = io.WriteString(w, `{"ok":false,"error":"invalid_auth"}`)
		return
	}
	_, _ = fmt.Fprintf(w, `{"ok":true,"url":"wss://%s/link/?ticket=%s"}`, socketHost, s.ticket)
}

func (s *fakeSlack) link(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("ticket") != s.ticket {
		http.Error(w, "ticket", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow() //nolint:errcheck // 이미 닫힌 연결이면 오류
	hello := fmt.Sprintf(`{"type":"hello","num_connections":1,"connection_info":{"app_id":%q}}`, slackAppID)
	if ws.Write(r.Context(), websocket.MessageText, []byte(hello)) != nil {
		return
	}
	s.join(ws)
	defer s.leave(ws)
	for {
		var ack struct {
			ID string `json:"envelope_id"`
		}
		if wsjson.Read(r.Context(), ws, &ack) != nil {
			return
		}
		s.mu.Lock()
		if acked, ok := s.waiting[ack.ID]; ok {
			close(acked)
			delete(s.waiting, ack.ID)
		}
		s.mu.Unlock()
	}
}

func (s *fakeSlack) join(ws *websocket.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conns = append(s.conns, ws)
	s.connects++
	close(s.joined)
	s.joined = make(chan struct{})
}

func (s *fakeSlack) leave(ws *websocket.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.conns {
		if c == ws {
			s.conns = append(s.conns[:i:i], s.conns[i+1:]...)
			return
		}
	}
}

// conn은 살아 있는 연결을 돌아가며 고른다. 없으면 생길 때까지 기다린다.
func (s *fakeSlack) conn(ctx context.Context) (*websocket.Conn, error) {
	for {
		s.mu.Lock()
		if n := len(s.conns); n > 0 {
			s.next++
			ws := s.conns[s.next%n]
			s.mu.Unlock()
			return ws, nil
		}
		joined := s.joined
		s.mu.Unlock()
		select {
		case <-joined:
		case <-ctx.Done():
			return nil, errors.New("관문의 Slack 연결이 없음")
		}
	}
}

// send는 이벤트를 envelope 하나로 보내고 ack를 받으면 돌아온다.
func (s *fakeSlack) send(ctx context.Context, payload []byte) error {
	ctx, cancel := context.WithTimeout(ctx, slackTimeout)
	defer cancel()
	ws, err := s.conn(ctx)
	if err != nil {
		return err
	}
	id, acked := rand.Text(), make(chan struct{})
	s.mu.Lock()
	s.waiting[id] = acked
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiting, id)
		s.mu.Unlock()
	}()
	message, err := json.Marshal(map[string]any{
		"type": "events_api", "envelope_id": id, "accepts_response_payload": false, "payload": json.RawMessage(payload),
	})
	if err != nil {
		return err
	}
	// 쓰는 도중에 ctx가 끝나면 라이브러리가 연결을 끊는다. 기한은 ack를 기다릴 때만 본다.
	if err := ws.Write(context.WithoutCancel(ctx), websocket.MessageText, message); err != nil {
		return fmt.Errorf("envelope 보내기: %w", err)
	}
	select {
	case <-acked:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("ack를 기다리다 멈춤: %w", ctx.Err())
	}
}

// tunnelListener는 CONNECT로 연 연결을 안쪽 TLS 서버에 넘긴다. 바깥으로는 연결하지 않는다.
type tunnelListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
	addr   net.Addr
}

func (l *tunnelListener) connect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect || r.Host != openHost+":443" && r.Host != socketHost+":443" {
		http.Error(w, "가짜 Slack이 아닌 곳으로는 연결하지 않음", http.StatusForbidden)
		return
	}
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = conn.Close()
		return
	}
	select {
	case l.conns <- conn:
	case <-l.closed:
		_ = conn.Close()
	}
}

func (l *tunnelListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *tunnelListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *tunnelListener) Addr() net.Addr { return l.addr }

// selfSigned는 하루짜리 인증서를 만든다. 개인키는 파일로 쓰지 않는다.
func selfSigned(hosts ...string) ([]byte, tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "loadgen"}, DNSNames: hosts,
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
