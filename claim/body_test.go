package claim

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.temporal.io/sdk/temporal"

	"github.com/ai-workkit/bot-runtime/task"
)

func bodyRef(data []byte) task.BodyRef {
	r := refTo(data)
	return task.BodyRef{URI: r.URI, SHA256: r.SHA256, Size: r.Size}
}

func readBody(t *testing.T, s *Store, ref task.BodyRef) (data []byte, err error) {
	t.Helper()
	inActivity(t, func(ctx context.Context) { data, err = (&Reader{s}).Body(ctx, ref) })
	return data, err
}

func TestReader_ReadsBody(t *testing.T) {
	c := loadCodec(t, "k")
	body := []byte(`{"text":"` + strings.Repeat("가", 60_000) + `"}`)
	s, _ := serve(t, c, seal(t, c, body))
	if got, err := readBody(t, s, bodyRef(body)); err != nil || !bytes.Equal(got, body) {
		t.Errorf("%d바이트, 오류 %v", len(got), err)
	}
}

// 바뀐 객체와 다른 버킷은 다시 해도 같으므로 다시 시도하지 않는다.
func TestReader_FinalErrors(t *testing.T) {
	c := loadCodec(t, "k")
	body := []byte(`{"a":1}`)
	s, _ := serve(t, c, seal(t, c, []byte(`{"a":2}`)))
	_, err := readBody(t, s, bodyRef(body))
	wantType(t, err, ErrTypeMismatch)
	foreign := bodyRef(body)
	foreign.URI = strings.Replace(foreign.URI, "claims", "other", 1)
	_, err = readBody(t, s, foreign)
	wantType(t, err, ErrTypeURI)
}

func TestReader_RetriesLater(t *testing.T) {
	c := loadCodec(t, "k")
	body := []byte(`{"a":1}`)
	unknown, _ := serve(t, c, seal(t, loadCodec(t, "new"), body))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	t.Cleanup(server.Close)
	refused := NewReader(c, Bucket{Endpoint: server.URL, Region: "us-east-1", Name: testBucket, AccessKey: "a", SecretKey: "s"}).store
	for name, s := range map[string]*Store{"모르는 키": unknown, "저장소의 거부": refused} {
		_, err := readBody(t, s, bodyRef(body))
		app, ok := errors.AsType[*temporal.ApplicationError](err)
		if !ok || app.Type() != ErrTypeRead || app.NonRetryable() || app.NextRetryDelay() != bodyRetry {
			t.Errorf("%s: 오류 %v, 기대값은 %s 뒤에 다시 시도하는 %s", name, err, bodyRetry, ErrTypeRead)
		}
	}
}

func TestReadBucket(t *testing.T) {
	dir := t.TempDir()
	file := func(name, text string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	full := map[string]string{
		EndpointEnv: "http://127.0.0.1:1", BucketEnv: testBucket,
		AccessKeyFileEnv: file("access", "id\n"), SecretKeyFileEnv: file("secret", "key\n"),
	}
	read := func(edit map[string]string) (*Bucket, error) {
		return ReadBucket(func(name string) string {
			if value, ok := edit[name]; ok {
				return value
			}
			return full[name]
		})
	}
	want := Bucket{Endpoint: "http://127.0.0.1:1", Region: "us-east-1", Name: testBucket, AccessKey: "id", SecretKey: "key"}
	if got, err := read(nil); err != nil || *got != want {
		t.Errorf("설정 %+v, 오류 %v", got, err)
	}
	if got, err := ReadBucket(func(string) string { return "" }); got != nil || err != nil {
		t.Errorf("설정이 없는데 %+v, 오류 %v", got, err)
	}
	for name := range full {
		if _, err := read(map[string]string{name: ""}); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s가 없을 때 오류 %v", name, err)
		}
	}
	if _, err := read(map[string]string{SecretKeyFileEnv: file("empty", "\n")}); err == nil {
		t.Error("빈 키 파일을 받아들임")
	}
}
