package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"path/filepath"
	"testing"
)

// 하나라도 적었으면 주소와 서명 키가 모두 맞아야 한다. 잘못 적은 채 뜨면 제안을 내는 실행이 모두 실패한다.
func TestOntology(t *testing.T) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	key, bad := filepath.Join(dir, "key"), filepath.Join(dir, "bad")
	write(t, key, base64.StdEncoding.EncodeToString(der)+"\n")
	write(t, bad, "키가 아님")
	const address = "https://ontology.example.com"
	for name, c := range map[string]struct {
		url, key, ca string
		signs, ok    bool
	}{
		"모두 비움":      {"", "", "", false, true},
		"주소와 키":      {address, key, "", true, true},
		"주소만":        {address, "", "", false, false},
		"키만":         {"", key, "", false, false},
		"CA만":        {"", "", bad, false, false},
		"형식이 다른 키":   {address, bad, "", false, false},
		"인증서가 없는 CA": {address, key, bad, false, false},
	} {
		env := map[string]string{ontologyURL: c.url, signingKeyFile: c.key, ontologyCAFile: c.ca}
		_, signer, err := ontology(func(name string) string { return env[name] })
		if (signer != nil) != c.signs || (err == nil) != c.ok {
			t.Errorf("%s: %v %v", name, signer != nil, err)
		}
	}
}
