package workbot

import (
	"strings"

	"github.com/ai-workkit/work-bot/card"
)

var unescaper = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")

// mrkdwn은 카드를 output.v1의 본문으로 바꾼다. 이스케이프와 링크, 멘션 검사는 게시기가 다시 하므로 카드의 이스케이프를 푼다.
func mrkdwn(blocks []card.Block) string {
	var parts []string
	for _, b := range blocks {
		text := unescaper.Replace(b.Text.Text)
		if b.Type == "header" {
			text = "*" + text + "*"
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n")
}
