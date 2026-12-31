package claim

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-runtime/codec"
	"github.com/ai-workkit/bot-runtime/task"
)

// ErrTypeRead는 저장소에서 본문을 읽지 못해 다시 시도하는 ApplicationError의 종류다.
const ErrTypeRead = "claim_read"

// 측정값이 아닌 설계 값이다.
const (
	bodyTimeout = 20 * time.Second // 활동의 heartbeat 상한 30초보다 짧아야 한다
	bodyRetry   = 30 * time.Second // 활동은 세 번까지 시도한다. 기본 간격이면 몇 초 만에 다 쓴다
)

// PutBody는 workflowID로 곧 시작할 실행의 이벤트 본문을 쓴다. 활동의 Put과 달리 워크플로 밖의 디스패처가 부른다.
// 시작하지 못한 실행의 객체는 Clean이 히스토리가 없는 실행의 것으로 보고 지운다.
func (s *Store) PutBody(ctx context.Context, namespace, workflowID string, body []byte) (*task.BodyRef, error) {
	ref, err := s.write(ctx, namespace, workflowID, body)
	if err != nil {
		return nil, err
	}
	return &task.BodyRef{URI: ref.URI, SHA256: ref.SHA256, Size: ref.Size}, nil
}

// Reader는 이벤트 본문을 읽기만 한다. 모델을 부르는 워커가 쓰므로 DB 접속도 쓰기 권한도 받지 않는다.
type Reader struct{ store *Store }

// NewReader는 저장소에 연결하지 않는다. 연결을 확인하려면 버킷의 목록 권한이 있어야 하는데 워커에는 주지 않는다.
func NewReader(c *codec.Codec, b Bucket) *Reader {
	return &Reader{&Store{codec: c, s3: newClient(b), bucket: b.Name}}
}

// Body는 task.Bodies를 구현한다. 활동 안에서만 부른다.
func (r *Reader) Body(ctx context.Context, ref task.BodyRef) ([]byte, error) {
	limited, cancel := context.WithTimeout(ctx, bodyTimeout)
	defer cancel()
	data, err := r.store.Get(limited, Value{Ref: &Ref{URI: ref.URI, SHA256: ref.SHA256, Size: ref.Size}})
	if _, final := errors.AsType[*temporal.ApplicationError](err); err == nil || final || ctx.Err() != nil {
		return data, err
	}
	return nil, temporal.NewApplicationErrorWithOptions("이벤트 본문을 읽지 못함", ErrTypeRead,
		temporal.ApplicationErrorOptions{Cause: err, NextRetryDelay: bodyRetry})
}

// 버킷 설정의 환경 변수. 디스패처와 활동 워커가 같은 이름을 쓴다. 계정은 프로세스마다 다르다.
const (
	EndpointEnv      = "CLAIM_S3_ENDPOINT"
	BucketEnv        = "CLAIM_S3_BUCKET"
	RegionEnv        = "CLAIM_S3_REGION" // 비면 us-east-1
	AccessKeyFileEnv = "CLAIM_S3_ACCESS_KEY_FILE"
	SecretKeyFileEnv = "CLAIM_S3_SECRET_KEY_FILE"
)

// ReadBucket은 환경 변수에서 버킷 설정을 읽는다. 모두 비면 nil이고, 일부만 있으면 오류다.
func ReadBucket(getenv func(string) string) (*Bucket, error) {
	b := Bucket{Endpoint: getenv(EndpointEnv), Name: getenv(BucketEnv), Region: getenv(RegionEnv)}
	access, secret := getenv(AccessKeyFileEnv), getenv(SecretKeyFileEnv)
	if cmp.Or(b.Endpoint, b.Name, b.Region, access, secret) == "" {
		return nil, nil
	}
	b.Region = cmp.Or(b.Region, "us-east-1")
	var errs []error
	for name, value := range map[string]string{EndpointEnv: b.Endpoint, BucketEnv: b.Name} {
		if value == "" {
			errs = append(errs, fmt.Errorf("claim: 환경 변수 %s가 없음", name))
		}
	}
	var accessErr, secretErr error
	b.AccessKey, accessErr = readKey(AccessKeyFileEnv, access)
	b.SecretKey, secretErr = readKey(SecretKeyFileEnv, secret)
	if err := errors.Join(append(errs, accessErr, secretErr)...); err != nil {
		return nil, err
	}
	return &b, nil
}

func readKey(name, path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("claim: 환경 변수 %s가 없음", name)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("claim: %s: %w", name, err)
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", fmt.Errorf("claim: %s의 파일이 비어 있음", name)
	}
	return value, nil
}
