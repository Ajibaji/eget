package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSha256AssetVerifier(t *testing.T) {
	data := []byte("binary")
	good := fmt.Sprintf("%x", sha256.Sum256(data))
	for body, ok := range map[string]bool{
		good + "\n":              true,
		good + "  tool.tar.gz\n": true,
		strings.ToUpper(good):    true,
		strings.Repeat("ab", 64): false, // sha512-sized: used to panic
		"":                       false,
		"<html>not found</html>": false,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, body)
		}))
		err := (&Sha256AssetVerifier{AssetURL: srv.URL}).Verify(data)
		srv.Close()
		if (err == nil) != ok {
			t.Errorf("checksum file %q: err = %v", body, err)
		}
	}
}
