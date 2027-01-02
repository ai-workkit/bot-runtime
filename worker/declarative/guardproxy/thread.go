package guardproxy

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"

	"github.com/ai-workkit/work-bot/slackevent"
)

const (
	slackURL   = "https://slack.com"
	threadTool = "thread_replies"
	threadBody = 128 << 10 // 답글 하나가 110바이트쯤이라 다섯 쪽(500개)이 들어간다
	threadCall = 6         // 한 번 읽을 때 프록시가 Slack에 보내는 요청의 상한
)

// channelID는 프록시 설정의 경로에 그대로 적을 수 있는 방 id다. 1:1 대화(D)는 프록시도 거부한다.
var channelID = regexp.MustCompile(`^[CG][A-Z0-9]{1,31}$`)

// Threads는 Slack 스레드를 읽을 때마다 그 스레드 하나만 적은 프록시를 띄운다. work-bot의 route.ThreadReader다.
type Threads struct {
	launcher  Launcher
	tokenFile string
	url       string
}

// NewThreads의 path는 bot-guard 실행 파일, tokenFile은 Slack 읽기 토큰의 파일, dir은 NewLauncher의 dir과 같다.
// 토큰은 프록시만 읽는다. 여기서는 경로만 설정에 옮긴다.
func NewThreads(path, tokenFile, dir string) (*Threads, error) {
	if !filepath.IsAbs(path) || !filepath.IsAbs(tokenFile) || !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("guardproxy: 실행 파일, 토큰 파일, 디렉터리는 절대 경로여야 함: %q, %q, %q", path, tokenFile, dir)
	}
	return &Threads{launcher: Launcher{path: path, dir: dir}, tokenFile: tokenFile, url: slackURL}, nil
}

// RepliesAfter는 threadTS 스레드에서 afterTS 뒤의 답글을 모두 돌려준다. 하나라도 읽지 못하면 오류다.
func (t *Threads) RepliesAfter(ctx context.Context, channel, threadTS, afterTS string) (_ []slackevent.Message, err error) {
	if !channelID.MatchString(channel) || !slackevent.ValidTS(threadTS) || !slackevent.ValidTS(afterTS) {
		return nil, errors.New("guardproxy: 읽을 수 있는 방이나 스레드가 아님")
	}
	client, stop, err := t.launcher.start(ctx, func(string) (map[string]any, error) {
		return t.config(channel, threadTS, afterTS), nil
	})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, stop()) }()

	text, failed, err := client.Call(ctx, threadTool, []byte("{}"))
	if err != nil {
		return nil, err
	}
	if failed {
		return nil, fmt.Errorf("guardproxy: 스레드를 읽지 못함: %s", text)
	}
	var replies []slackevent.Message
	if json.Unmarshal([]byte(text), &replies, json.RejectUnknownMembers(true)) != nil || replies == nil {
		// 잘린 응답도 여기로 온다. Slack의 글이 섞일 수 있어 응답과 오류를 붙이지 않는다
		return nil, fmt.Errorf("guardproxy: 모르는 모양의 답글 목록(%d바이트)", len(text))
	}
	return replies, nil
}

// config는 스레드 하나를 읽는 도구만 있는 프록시 설정이다. 형식은 bot-guard README 「도구 프록시」.
func (t *Threads) config(channel, threadTS, afterTS string) map[string]any {
	return map[string]any{
		"version": 1,
		"limits":  map[string]any{"body_bytes": threadBody, "calls_per_minute": threadCall * attempts},
		"upstreams": map[string]any{"slack": map[string]any{
			"base_url": t.url, "token_file": t.tokenFile, "accept": "application/json",
		}},
		"tools": []map[string]any{{
			"name": threadTool, "description": "부른 뒤에 달린 답글", "upstream": "slack",
			"path": "/api/conversations.replies?channel=" + channel + "&ts=" + threadTS + "&oldest=" + afterTS,
			"args": map[string]any{},
		}},
	}
}
