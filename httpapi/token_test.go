package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestTokenSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "token")
		mtime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		write := func(tok string) {
			if err := os.WriteFile(path, []byte(tok), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, mtime, mtime); err != nil {
				t.Fatal(err)
			}
		}
		var ts *TokenSource
		valid := func(tok string) bool {
			r := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
			r.Header.Set("Authorization", "Bearer "+tok)
			return ts.Valid(r)
		}

		ts = NewTokenSource(filepath.Join(t.TempDir(), "missing"))
		if valid("") || valid("x") {
			t.Error("a missing token file authenticates")
		}

		write("token-aaaa")
		ts = NewTokenSource(path)
		if !valid("token-aaaa") {
			t.Fatal("token not accepted")
		}
		// Same size and modification time: only the content tells.
		write("token-bbbb")
		time.Sleep(5 * time.Second)
		if !valid("token-bbbb") || valid("token-aaaa") {
			t.Error("rotated token not picked up")
		}
		write("\n")
		time.Sleep(5 * time.Second)
		if valid("") || valid("token-bbbb") {
			t.Error("an empty token file authenticates")
		}
	})
}
