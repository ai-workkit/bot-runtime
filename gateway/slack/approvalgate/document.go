package approvalgate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/ai-workkit/bot-approval/signature"

	"github.com/ai-workkit/bot-runtime/internal/signedhttp"
	"github.com/ai-workkit/bot-runtime/publish/document"
)

const documentTimeout = 10 * time.Second // 측정값이 아닌 설계 값이다

// noDocument는 다시 읽어도 문서가 나오지 않는 응답이다. 답에 code가 없는 404는 API가 꺼진 것이라 들지 않는다.
var noDocument = map[int][]string{
	http.StatusBadRequest: {"bad_request"},
	http.StatusNotFound:   {"unknown_proposal", "no_envelope"},
	http.StatusGone:       {"expired"},
}

// Documents는 승인 게이트에서 승인 문서를 읽는다. 버튼을 넘기는 Gate와 같은 키를 쓰고, 할 수 있는 일은 이 읽기뿐이다.
// 계약: bot-approval docs/gate-api.md의 GET /v1/approvals/<제안 ID>/envelope
type Documents struct{ client *signedhttp.Client }

// NewDocuments는 주소와 키를 확인한다.
func NewDocuments(c Config) (*Documents, error) {
	client, err := signedhttp.New(c, "runtime", "v1/approvals")
	if err != nil {
		return nil, fmt.Errorf("approvalgate: 승인 게이트의 %w", err)
	}
	return &Documents{client}, nil
}

// Fetch는 제안의 승인 문서를 읽는다. 서명 전이면 document.ErrNotReady다. 오류에 문서의 내용을 넣지 않는다.
func (d *Documents) Fetch(ctx context.Context, proposalID string) (document.Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, documentTimeout)
	defer cancel()
	status, data, err := d.client.At(proposalID + "/envelope").Get(ctx)
	if err != nil {
		return document.Answer{}, fmt.Errorf("승인 게이트 호출: %w", err)
	}
	if status == http.StatusOK {
		if len(data) == 0 || len(data) > signature.MaxEnvelopeBytes {
			return document.Answer{}, fmt.Errorf("승인 문서가 %d바이트. 상한은 %d", len(data), signature.MaxEnvelopeBytes)
		}
		return document.Answer{Envelope: data}, nil
	}
	var answer Answer
	_ = json.Unmarshal(data, &answer) // JSON이 아니면 code가 비고 아래에서 오류가 된다
	switch {
	case status == http.StatusConflict && answer.Code == "not_signed":
		return document.Answer{}, document.ErrNotReady
	case slices.Contains(noDocument[status], answer.Code):
		return document.Answer{Code: answer.Code}, nil
	}
	return document.Answer{}, fmt.Errorf("승인 게이트 응답 HTTP %d: code %q", status, answer.Code)
}
