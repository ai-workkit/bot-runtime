package task

import (
	"context"
	"encoding/json/jsontext"
	"errors"
)

// Bodies는 body_ref가 가리키는 이벤트 본문을 읽는다. claim.Reader가 구현한다.
type Bodies interface {
	Body(ctx context.Context, ref BodyRef) ([]byte, error)
}

// ErrNoBodies는 body_ref로 받은 본문을 읽을 저장소가 설정되지 않았다는 오류다. 빈 본문으로 처리하지 않는다.
var ErrNoBodies = errors.New("body_ref로 넘긴 본문을 읽을 저장소 설정이 없음")

// Load는 본문이 Body에 든 Input을 돌려준다. BodyRef가 없으면 받은 값 그대로다. b는 nil이어도 된다.
func (in *Input) Load(ctx context.Context, b Bodies) (*Input, error) {
	if in == nil || in.BodyRef == nil {
		return in, nil
	}
	if b == nil {
		return nil, ErrNoBodies
	}
	body, err := b.Body(ctx, *in.BodyRef)
	if err != nil {
		return nil, err
	}
	loaded := *in
	loaded.Body, loaded.BodyRef = jsontext.Value(body), nil
	return &loaded, nil
}
