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
			_, err := d.Fetch(t.Context(), "https://files.example/world.zip", io.Discard, 1<<20)
			return err
		})
		if !errors.Is(err, errStalled) || attempts != 3 {
			t.Fatalf("after %d attempts: %v", attempts, err)
		}
	})
}

// A FIFO in place of a sidecar JAR would block a plain open until a
// writer comes.
func TestVerifyRefusesAFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geyser.jar")
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
	// The digest of empty input, which is what a FIFO without a writer reads as.
	sum, err := ParseChecksum("sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	if err != nil {
		t.Fatal(err)
	}
	if sum.VerifyFile(path) {
		t.Error("accepted a FIFO")
	}
}

func TestInvalidDownloadURLIsPrivate(t *testing.T) {
	var d Downloader
	_, err := d.Fetch(t.Context(), "https://example.invalid/invalid%?key=private-marker", io.Discard, 1<<20)
	if err == nil || strings.Contains(err.Error(), "private-marker") {
		t.Fatal("malformed URL must fail without disclosing query parameters")
	}
}
