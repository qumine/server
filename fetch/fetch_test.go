package fetch

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// Only a failure of the network or the service is worth another attempt. Each
// case is a real error of Fetch, and where the request itself fails also of
// the plain client, whose *url.Error calls itself a net.Error whatever
// it wraps.
func TestTemporary(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/closed":
			panic(http.ErrAbortHandler)
		case "/cut":
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "part")
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		case "/redirect":
			http.Redirect(w, r, "http://files.example/", http.StatusFound)
		case "/503":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/404":
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = io.WriteString(w, "content")
		}
	})
	serve := func(http2 bool) *httptest.Server {
		s := httptest.NewUnstartedServer(handler)
		s.EnableHTTP2 = http2
		s.StartTLS()
		t.Cleanup(s.Close)
		s.Client().CheckRedirect = HTTPSRedirectsOnly
		return s
	}
	h1, h2, down := serve(false), serve(true), serve(false)
	down.Close()
	private := h1.Client().Transport.(*http.Transport).Clone()
	private.DialContext = (&net.Dialer{ControlContext: func(context.Context, string, string, syscall.RawConn) error {
		return errors.New("private destination")
	}}).DialContext
	full := writerFunc(func([]byte) (int, error) {
		return 0, &os.PathError{Op: "write", Path: "world.zip", Err: syscall.ENOSPC}
	})

	for _, tc := range []struct {
		name   string
		client *http.Client
		url    string
		w      io.Writer
		want   bool
	}{
		{"closed before the reply", h1.Client(), h1.URL + "/closed", io.Discard, true},
		{"cut short", h1.Client(), h1.URL + "/cut", io.Discard, true},
		{"HTTP/2 stream reset before the reply", h2.Client(), h2.URL + "/closed", io.Discard, true},
		{"HTTP/2 stream reset in the body", h2.Client(), h2.URL + "/cut", io.Discard, true},
		{"connection refused", down.Client(), down.URL, io.Discard, true},
		{"service unavailable", h1.Client(), h1.URL + "/503", io.Discard, true},
		{"not found", h1.Client(), h1.URL + "/404", io.Discard, false},
		{"untrusted certificate", HTTPClient(), h1.URL, io.Discard, false},
		{"refused redirect", h1.Client(), h1.URL + "/redirect", io.Discard, false},
		{"refused private destination", &http.Client{Transport: private}, h1.URL, io.Discard, false},
		{"full disk", h1.Client(), h1.URL, full, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := (&Downloader{Client: tc.client}).Fetch(t.Context(), tc.url, tc.w, 1<<20)
			if err == nil || temporary(err) != tc.want {
				t.Errorf("Fetch: temporary = %t for %v", temporary(err), err)
			}
			resp, err := tc.client.Get(tc.url)
			if err == nil {
				resp.Body.Close()
			} else if temporary(err) != tc.want {
				t.Errorf("client: temporary = %t for %v", temporary(err), err)
			}
		})
	}
	err := os.Rename(filepath.Join(t.TempDir(), "missing"), "world.zip")
	if temporary(err) {
		t.Errorf("temporary: %v", err)
	}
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
