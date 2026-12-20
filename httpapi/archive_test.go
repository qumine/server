package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// unzip returns the entries of a zip by name: a file's content, or "/"
// for a directory.
func unzip(t *testing.T, body []byte) (map[string]string, map[string]uint16) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	files, methods := map[string]string{}, map[string]uint16{}
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/") {
			files[f.Name] = "/"
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("%s: %v", f.Name, err)
		}
		files[f.Name], methods[f.Name] = string(b), f.Method
	}
	return files, methods
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestArchive(t *testing.T) {
	e := newEnv(t)
	tree := map[string]string{
		"server.properties":                      "motd=hi\n",
		"plugins/A.jar":                          "PK not really a jar",
		"plugins/conf/config.yml":                strings.Repeat("key: value\n", 100),
		"plugins/.qumine/x":                      "not the agent's",
		"world/region/r.0.0.mca":                 "region",
		".qumine/addons.json":                    "{}",
		".server.properties.upload-0123456789ab": "half an upload",
		"plugins/.config.yml.upload-":            "a user's file",
	}
	for name, content := range tree {
		p := filepath.Join(e.data, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(e.data, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("server.properties", filepath.Join(e.data, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("plugins", filepath.Join(e.data, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(e.data, "plugins/pipe"), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, body := e.do(t, "GET", "/v1/files/?archive=zip", nil, token)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/zip" || resp.ContentLength != -1 {
		t.Fatalf("archive of the root = %d %q length %d: %.200s", resp.StatusCode, resp.Header.Get("Content-Type"), resp.ContentLength, body)
	}
	files, methods := unzip(t, body)
	want := map[string]string{"empty/": "/", "plugins/": "/", "plugins/conf/": "/", "plugins/.qumine/": "/", "world/": "/", "world/region/": "/"}
	for name, content := range tree {
		if !strings.HasPrefix(name, ".qumine/") && !strings.HasPrefix(name, ".server.properties.upload-") {
			want[name] = content
		}
	}
	if got, w := keys(files), keys(want); !slices.Equal(got, w) {
		t.Errorf("entries = %q, want %q", got, w)
	}
	for name, content := range want {
		if files[name] != content {
			t.Errorf("%s = %q, want %q", name, files[name], content)
		}
	}
	if methods["plugins/A.jar"] != zip.Store || methods["world/region/r.0.0.mca"] != zip.Store || methods["plugins/conf/config.yml"] != zip.Deflate {
		t.Errorf("methods = %v", methods)
	}

	// Names are relative to the path; .qumine is left out at the root only.
	_, body = e.do(t, "GET", "/v1/files/plugins?archive=zip", nil, token)
	files, _ = unzip(t, body)
	if got, w := keys(files), []string{".config.yml.upload-", ".qumine/", ".qumine/x", "A.jar", "conf/", "conf/config.yml"}; !slices.Equal(got, w) {
		t.Errorf("archive of plugins = %q, want %q", got, w)
	}
	_, body = e.do(t, "GET", "/v1/files/server.properties?archive=zip", nil, token)
	if files, _ = unzip(t, body); len(files) != 1 || files["server.properties"] != "motd=hi\n" {
		t.Errorf("archive of a file = %v", files)
	}
	for q, code := range map[string]int{"missing?archive=zip": 404, "plugins/pipe?archive=zip": 409, "plugins?archive=tar": 400} {
		if resp, _ := e.do(t, "GET", "/v1/files/"+q, nil, token); resp.StatusCode != code {
			t.Errorf("GET %s = %d, want %d", q, resp.StatusCode, code)
		}
	}
}

// hookWriter is a ResponseWriter that calls onWrite before each write.
type hookWriter struct {
	header  http.Header
	code    int
	n       int
	onWrite func()
}

func (w *hookWriter) Header() http.Header { return w.header }

func (w *hookWriter) WriteHeader(code int) { w.code = code }

func (w *hookWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = 200
	}
	w.onWrite()
	w.n += len(p)
	return len(p), nil
}

func archiveRequest(ctx context.Context) *http.Request {
	r := httptest.NewRequestWithContext(ctx, "GET", "/v1/files/?archive=zip", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func TestArchiveOneAtATime(t *testing.T) {
	e := newEnv(t)
	if err := os.WriteFile(filepath.Join(e.data, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	first := &hookWriter{header: http.Header{}, onWrite: func() {
		select {
		case <-entered:
		default:
			close(entered)
			<-release
		}
	}}
	go func() {
		defer close(done)
		e.server.Handler().ServeHTTP(first, archiveRequest(t.Context()))
	}()
	<-entered
	if resp, b := e.do(t, "GET", "/v1/files/?archive=zip", nil, token); resp.StatusCode != http.StatusConflict {
		t.Errorf("second archive = %d %s, want 409", resp.StatusCode, b)
	}
	// Single files are not archives.
	if resp, _ := e.do(t, "GET", "/v1/files/a.txt", nil, token); resp.StatusCode != http.StatusOK {
		t.Errorf("download while archiving = %d", resp.StatusCode)
	}
	close(release)
	<-done
	if first.code != 200 {
		t.Errorf("first archive = %d", first.code)
	}
	if resp, _ := e.do(t, "GET", "/v1/files/?archive=zip", nil, token); resp.StatusCode != http.StatusOK {
		t.Errorf("archive after the first ended = %d", resp.StatusCode)
	}
}

// A client that goes away stops the walk.
func TestArchiveCancel(t *testing.T) {
	e := newEnv(t)
	const files, size = 2, 256 << 10
	for i := range files {
		b := make([]byte, size)
		_, _ = rand.Read(b)
		if err := os.WriteFile(filepath.Join(e.data, strings.Repeat("f", i+1)+".jar"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The writer keeps accepting: only the context can stop the walk.
	w := &hookWriter{header: http.Header{}, onWrite: cancel}
	e.server.Handler().ServeHTTP(w, archiveRequest(ctx))
	if w.code != 200 || w.n >= size {
		t.Errorf("archive after the client left = %d, %d bytes written of %d", w.code, w.n, files*size)
	}
	if resp, _ := e.do(t, "GET", "/v1/files/?archive=zip", nil, token); resp.StatusCode != http.StatusOK {
		t.Errorf("archive after a cancelled one = %d", resp.StatusCode)
	}
}
