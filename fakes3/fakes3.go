// Package fakes3 is a test-only S3-like endpoint for one multipart upload.
package fakes3

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
)

// Server accepts UploadPart requests (PUT ...?partNumber=N&uploadId=U) for
// one multipart upload and reassembles the object. It runs on httptest's
// in-memory network, where its Client reaches it under any host; Handler
// serves it elsewhere.
type Server struct {
	*httptest.Server
	mu    sync.Mutex
	parts map[int][]byte
	// FailOnce makes the first PUT of these part numbers return 500.
	FailOnce map[int]bool
	// Reject makes every PUT return this status (e.g. 403).
	Reject int
	puts   atomic.Int32
	errs   []error
}

func New(t *testing.T) *Server {
	f := &Server{parts: map[int][]byte{}, FailOnce: map[int]bool{}}
	f.Server = httptest.NewTestServer(t, http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *Server) Handler() http.Handler { return f.Config.Handler }

func (f *Server) serve(w http.ResponseWriter, r *http.Request) {
	f.puts.Add(1)
	if r.Method != http.MethodPut {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	n, err := strconv.Atoi(q.Get("partNumber"))
	if err != nil || q.Get("uploadId") != "upload-1" || q.Get("X-Amz-Signature") == "" {
		http.Error(w, "<Error><Code>SignatureDoesNotMatch</Code></Error>", http.StatusForbidden)
		return
	}
	if r.ContentLength < 0 || len(r.TransferEncoding) > 0 {
		f.fail(fmt.Errorf("part %d sent without Content-Length", n))
		http.Error(w, "<Error><Code>MissingContentLength</Code></Error>", http.StatusLengthRequired)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	if int64(len(body)) != r.ContentLength {
		f.fail(fmt.Errorf("part %d: body %d != Content-Length %d", n, len(body), r.ContentLength))
	}
	f.mu.Lock()
	reject, failOnce := f.Reject, f.FailOnce[n]
	delete(f.FailOnce, n)
	if reject == 0 && !failOnce {
		f.parts[n] = body
	}
	f.mu.Unlock()
	switch {
	case reject != 0:
		// Like a proxy's error page, it echoes the signed request.
		http.Error(w, "<Error><Code>AccessDenied</Code><Resource>"+r.URL.RequestURI()+"</Resource></Error>", reject)
	case failOnce:
		http.Error(w, "<Error><Code>InternalError</Code></Error>", http.StatusInternalServerError)
	default:
		w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, n))
		w.WriteHeader(http.StatusOK)
	}
}

func (f *Server) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs = append(f.errs, err)
}

// PartURLs returns n pre-signed-looking part URLs under base.
func (f *Server) PartURLs(base string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s/bucket/.staging/b1/archive?partNumber=%d&uploadId=upload-1&X-Amz-Signature=secret%d", base, i+1, i)
	}
	return out
}

// Parts returns the sizes of the uploaded parts, in order.
func (f *Server) Parts() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var sizes []int
	for _, n := range slices.Sorted(maps.Keys(f.parts)) {
		sizes = append(sizes, len(f.parts[n]))
	}
	return sizes
}

// Object reassembles the parts like CompleteMultipartUpload, failing on
// gaps or protocol errors.
func (f *Server) Object(t *testing.T) []byte {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, err := range f.errs {
		t.Error(err)
	}
	var buf bytes.Buffer
	for i := 1; i <= len(f.parts); i++ {
		p, ok := f.parts[i]
		if !ok {
			t.Fatalf("part %d missing (parts: %d)", i, len(f.parts))
		}
		buf.Write(p)
	}
	return buf.Bytes()
}

func (f *Server) PutCount() int { return int(f.puts.Load()) }
