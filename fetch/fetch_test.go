package fetch

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
)

// A download that stops sending is cancelled after stallTimeout and
// retried as a temporary failure.
func TestFetchStallIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "the first bytes")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			// No clean end of the body: the in-memory network would
			// deliver one even after the client closed the connection.
			panic(http.ErrAbortHandler)
		}))
		d := Downloader{Client: srv.Client()}
		attempts := 0
		err := Retry(t.Context(), 3, func() error {
			attempts++
			_, err := d.Fetch(t.Context(), "https://files.example/world.zip", io.Discard, 0)
			return err
		})
		if !errors.Is(err, errStalled) || attempts != 3 {
			t.Fatalf("after %d attempts: %v", attempts, err)
		}
	})
}

// A FIFO in place of an addon file would block a plain open until a
// writer comes.
func TestVerifyRefusesAFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plugin.jar")
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := ParseChecksum("sha256:" + strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := sum.Verify(path); ok || err != nil {
		t.Errorf("Verify = %v, %v", ok, err)
	}
}

func TestInvalidDownloadURLIsPrivate(t *testing.T) {
	var d Downloader
	_, err := d.Fetch(t.Context(), "https://example.invalid/invalid%?key=private-marker", io.Discard, 0)
	if err == nil || strings.Contains(err.Error(), "private-marker") {
		t.Fatal("malformed URL must fail without disclosing query parameters")
	}
}
