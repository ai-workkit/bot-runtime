package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 셋 모두 비면 지금처럼 질의 없이 뜬다. 하나라도 빠졌거나 앞 워커가 쓰는 디렉터리면 시작하지 않는다.
func TestStoredQueries(t *testing.T) {
	if q, release, err := storedQueries(getenv(nil), nil); q != nil || err != nil {
		t.Errorf("설정 없음: %v, %v", q, err)
	} else {
		release()
	}
	dir := t.TempDir()
	left := filepath.Join(dir, "q-dead")
	if err := os.Mkdir(left, 0o700); err != nil {
		t.Fatal(err)
	}
	full := map[string]string{queryGuard: "/bot-guard", queryConfig: "../../examples/proxy/ontology-queries.toml", queryDir: dir}
	for name := range full {
		part := maps.Clone(full)
		delete(part, name)
		if _, _, err := storedQueries(getenv(part), nil); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s 없음: 오류 %v", name, err)
		}
	}
	q, release, err := storedQueries(getenv(full), nil)
	if err != nil || q.Proxy == nil || q.Token == nil {
		t.Fatalf("%+v, %v", q, err)
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Errorf("죽은 워커의 디렉터리가 남음: %v", err)
	}
	if _, _, err := storedQueries(getenv(full), nil); err == nil || !strings.Contains(err.Error(), "다른 워커가 쓰는") {
		t.Errorf("쓰는 중인 디렉터리: 오류 %v", err)
	}
	release()
	if _, release, err = storedQueries(getenv(full), nil); err != nil {
		t.Fatal(err)
	}
	release()
}
