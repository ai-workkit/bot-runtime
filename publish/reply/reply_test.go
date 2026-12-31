package reply

import (
	"strings"
	"testing"
)

func TestCheckURL(t *testing.T) {
	for _, url := range []string{
		"https://hooks.slack.com/actions/T0EXAMPLE/1234567890/AbCdEf123",
		"https://hooks.slack.com/actions/T0EXAMPLE/1234/a_b-c",
	} {
		if err := CheckURL(url); err != nil {
			t.Errorf("%s: %v", url, err)
		}
	}
	for _, url := range badURLs {
		if err := CheckURL(url); err == nil {
			t.Errorf("%q: 받음", url)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("오류에 주소가 들어감: %v", err)
		}
	}
}

// badURLs는 버튼 응답 주소가 아닌 값이다. 표의 CHECK도 모두 거부한다.
var badURLs = []string{
	"",
	"http://hooks.slack.com/actions/T0/1/secret",
	"https://hooks.slack.com/services/T0/B0/secret", // 들어오는 웹훅
	"https://hooks.slack.com/actions/",
	"https://hooks.slack.com.example.com/actions/T0/1/secret",
	"https://example.com/actions/T0/1/secret",
	"https://hooks.slack.com@example.com/actions/T0/1/secret",
	"https://user:pass@hooks.slack.com/actions/T0/1/secret",
	"https://hooks.slack.com:8443/actions/T0/1/secret",
	"https://hooks.slack.com/actions/../services/T0/B0/secret",
	"https://hooks.slack.com/actions/%2e%2e/services/secret",
	"https://hooks.slack.com/actions/T0/1/secret?a=b",
	"https://hooks.slack.com/actions/T0/1/secret#a",
	"https://hooks.slack.com/actions/T0/1/secret\n",
	" https://hooks.slack.com/actions/T0/1/secret",
	"https://hooksXslack.com/actions/T0/1/secret",
	"http://169.254.169.254/latest/meta-data/",
}
