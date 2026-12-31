package signedhttp

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ai-workkit/bot-approval/reqauth"
)

func TestNew_WithoutProxy(t *testing.T) {
	key, err := reqauth.ParseKey(strings.Repeat("0b", 32))
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{URL: "https://approval.example.com", Key: key}, "runtime", "v1")
	if err != nil {
		t.Fatal(err)
	}
	if c.endpoint.client.Transport.(*http.Transport).Proxy != nil {
		t.Error("사내 서비스를 아웃바운드 프록시로 부름")
	}
}
