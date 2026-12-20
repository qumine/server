package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	agentv1 "github.com/qumine/server/api/agent/v1"
)

func TestFiles(t *testing.T) {
	e := newEnv(t)
	if resp, b := e.do(t, "PUT", "/v1/files/plugins/My%20Plugin/config.yml", strings.NewReader("a: 1\n"), token); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("put = %d %s", resp.StatusCode, b)
	}
	if b, _ := os.ReadFile(filepath.Join(e.data, "plugins/My Plugin/config.yml")); string(b) != "a: 1\n" {
		t.Fatalf("file = %q", b)
	}
	if resp, body := e.do(t, "GET", "/v1/files/plugins/My%20Plugin/config.yml", nil, token); resp.StatusCode != http.StatusOK || string(body) != "a: 1\n" {
		t.Errorf("get = %d %q", resp.StatusCode, body)
	}
	// Large downloads can resume.
	req, _ := http.NewRequest(http.MethodGet, "http://agent/v1/files/plugins/My%20Plugin/config.yml", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Range", "bytes=0-1")
	r, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusPartialContent {
		t.Errorf("range = %d", r.StatusCode)
	}
	if err := os.WriteFile(filepath.Join(e.data, "server.properties"), []byte("x=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do(t, "GET", "/v1/files/", nil, token)
	var list []agentv1.FileInfo
	if err := json.Unmarshal(body, &list); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d %s", resp.StatusCode, body)
	}
	if len(list) != 2 || list[0].Name != "plugins" || !list[0].Dir || list[1].Name != "server.properties" || list[1].Size != 4 {
		t.Errorf("list = %+v", list)
	}
	if resp, _ := e.do(t, "PUT", "/v1/files/plugins", strings.NewReader("x"), token); resp.StatusCode != http.StatusConflict {
		t.Errorf("put over a directory = %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "DELETE", "/v1/files/plugins", nil, token); resp.StatusCode != http.StatusConflict {
		t.Errorf("delete a non-empty directory = %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "DELETE", "/v1/files/plugins?recursive=true", nil, token); resp.StatusCode != http.StatusNoContent {
		t.Errorf("delete recursive = %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(e.data, "plugins")); !errors.Is(err, os.ErrNotExist) {
		t.Error("plugins not deleted")
	}
	if resp, _ := e.do(t, "DELETE", "/v1/files/", nil, token); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("delete the data directory = %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/v1/files/missing.txt", nil, token); resp.StatusCode != http.StatusNotFound {
		t.Errorf("get missing = %d", resp.StatusCode)
	}
	// Opening a FIFO for reading waits for a writer.
	if err := syscall.Mkfifo(filepath.Join(e.data, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if resp, _ := e.do(t, "GET", "/v1/files/pipe", nil, token); resp.StatusCode != http.StatusConflict {
		t.Errorf("get a FIFO = %d", resp.StatusCode)
	}
	// A full volume or quota is the client's to resolve. The body stands in
	// for the volume: io.Copy reports either side's error.
	for _, full := range []error{syscall.ENOSPC, syscall.EDQUOT} {
		req := httptest.NewRequest(http.MethodPut, "/v1/files/world.zip", iotest.ErrReader(full))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		e.server.Handler().ServeHTTP(rec, req)
		var apiErr agentv1.Error
		if rec.Code != http.StatusRequestEntityTooLarge || json.Unmarshal(rec.Body.Bytes(), &apiErr) != nil ||
			!strings.Contains(apiErr.Message, full.Error()) {
			t.Errorf("upload onto a full volume (%v) = %d %s", full, rec.Code, rec.Body)
		}
	}
}

func TestFilesConfinement(t *testing.T) {
	e := newEnv(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"escape":      outside,
		"secret-link": filepath.Join(outside, "secret"),
		"inside-link": "server.properties",
	} {
		if err := os.Symlink(target, filepath.Join(e.data, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(e.data, "server.properties"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{"/v1/files/escape/secret", "/v1/files/secret-link"} {
		if resp, body := e.do(t, "GET", p, nil, token); resp.StatusCode == http.StatusOK || strings.Contains(string(body), "secret") {
			t.Errorf("GET %s escaped: %d %s", p, resp.StatusCode, body)
		}
	}
	if resp, _ := e.do(t, "PUT", "/v1/files/escape/planted", strings.NewReader("x"), token); resp.StatusCode < 400 {
		t.Errorf("PUT through a symlink: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "DELETE", "/v1/files/escape/secret", nil, token); resp.StatusCode < 400 {
		t.Errorf("DELETE through a symlink: %d", resp.StatusCode)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Errorf("outside the data directory: %v", entries)
	}
	if resp, body := e.do(t, "GET", "/v1/files/inside-link", nil, token); resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Errorf("inside link: %d %s", resp.StatusCode, body)
	}

	// .qumine belongs to the agent: a planted .qumine/restoring would wipe
	// the volume at the next start. Links into it or to the data directory
	// do not help, nor does its absence (serve --no-server).
	for link, target := range map[string]string{"state": ".qumine", "self": ".", "scratch": ".qumine/tmp", "sentinel": ".qumine/restoring"} {
		if err := os.Symlink(target, filepath.Join(e.data, link)); err != nil {
			t.Fatal(err)
		}
	}
	if resp, _ := e.do(t, "PUT", "/v1/files/self/.qumine/restoring", strings.NewReader("x"), token); resp.StatusCode != http.StatusForbidden {
		t.Errorf("PUT self/.qumine/restoring without .qumine = %d, want 403", resp.StatusCode)
	}
	if _, err := os.Lstat(filepath.Join(e.data, ".qumine")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".qumine was created: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(e.data, ".qumine/tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.data, ".qumine/addons.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{".qumine/restoring", "state/restoring", "self/.qumine/restoring", "scratch/x", "sentinel/x/y"} {
		if resp, _ := e.do(t, "PUT", "/v1/files/"+p, strings.NewReader("x"), token); resp.StatusCode != http.StatusForbidden {
			t.Errorf("PUT %s = %d, want 403", p, resp.StatusCode)
		}
	}
	for _, p := range []string{".qumine?recursive=true", "state/addons.json", "self/.qumine?recursive=true"} {
		if resp, _ := e.do(t, "DELETE", "/v1/files/"+p, nil, token); resp.StatusCode != http.StatusForbidden {
			t.Errorf("DELETE %s = %d, want 403", p, resp.StatusCode)
		}
	}
	for dir, want := range map[string]int{".qumine": 2, ".qumine/tmp": 0} {
		if entries, err := os.ReadDir(filepath.Join(e.data, dir)); err != nil || len(entries) != want {
			t.Errorf("%s: %v %v", dir, entries, err)
		}
	}
	// Rejected before ServeMux cleans the path into a redirect.
	for _, p := range []string{"/v1/files/../etc/passwd", "/v1/files/a%2F..%2F..%2Fx", "/v1/files//"} {
		if code := e.raw(t, "GET", p, token); code != 400 {
			t.Errorf("GET %s = %d, want 400", p, code)
		}
		if code := e.raw(t, "GET", p, "bad"); code != 401 {
			t.Errorf("unauthenticated GET %s = %d, want 401", p, code)
		}
	}
}

func TestCleanFilePath(t *testing.T) {
	for in, want := range map[string]string{"": ".", "a/b/": "a/b", "..a/b..": "..a/b.."} {
		if got, err := cleanFilePath(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{"/abs", "a/../b", "a/./b", "a//b", `a\b`, "a\x00b"} {
		if _, err := cleanFilePath(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func etagOf(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func TestFilesETag(t *testing.T) {
	e := newEnv(t)
	content := []byte("motd=hi\n")
	if err := os.WriteFile(filepath.Join(e.data, "server.properties"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do(t, "GET", "/v1/files/server.properties", nil, token)
	if resp.StatusCode != http.StatusOK || string(body) != string(content) || resp.Header.Get("ETag") != etagOf(content) {
		t.Fatalf("get = %d %q etag %q, want %q", resp.StatusCode, body, resp.Header.Get("ETag"), etagOf(content))
	}
	req, _ := http.NewRequest(http.MethodGet, "http://agent/v1/files/server.properties", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("If-None-Match", etagOf(content))
	r, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusNotModified {
		t.Errorf("If-None-Match = %d, want 304", r.StatusCode)
	}
	big := filepath.Join(e.data, "big.bin")
	if err := os.WriteFile(big, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(big, agentv1.MaxHashedFile+1); err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest(http.MethodHead, "http://agent/v1/files/big.bin", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if r, err = e.srv.Client().Do(req); err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusOK || r.Header.Get("ETag") != "" {
		t.Errorf("file over MaxHashedFile = %d etag %q", r.StatusCode, r.Header.Get("ETag"))
	}
}

// noTemp fails when an upload's temporary file is left in dir.
func noTemp(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".upload-") {
			t.Errorf("temporary file left: %s", e.Name())
		}
	}
}

func TestPutConditions(t *testing.T) {
	e := newEnv(t)
	file := filepath.Join(e.data, "config.yml")
	old := []byte("a: 1\n")
	if err := os.WriteFile(file, old, 0o644); err != nil {
		t.Fatal(err)
	}
	tag := strings.Trim(etagOf(old), `"`)

	resp, b := e.do(t, "PUT", "/v1/files/config.yml?ifMatch="+tag, strings.NewReader("a: 2\n"), token)
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("ETag") != etagOf([]byte("a: 2\n")) {
		t.Fatalf("ifMatch equal = %d %s etag %q", resp.StatusCode, b, resp.Header.Get("ETag"))
	}
	// The old version no longer matches.
	if resp, b := e.do(t, "PUT", "/v1/files/config.yml?ifMatch="+tag, strings.NewReader("a: 3\n"), token); resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("ifMatch stale = %d %s", resp.StatusCode, b)
	}
	if got, _ := os.ReadFile(file); string(got) != "a: 2\n" {
		t.Errorf("file after a refused write = %q", got)
	}
	noTemp(t, e.data)
	if resp, _ := e.do(t, "PUT", "/v1/files/missing.yml?ifMatch="+tag, strings.NewReader("x"), token); resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("ifMatch on a missing file = %d", resp.StatusCode)
	}
	if _, err := os.Lstat(filepath.Join(e.data, "missing.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing.yml written: %v", err)
	}
	// A chunked upload must keep writing after it stops hashing.
	big := filepath.Join(e.data, "big.bin")
	payload := make([]byte, agentv1.MaxHashedFile+2)
	payload[len(payload)-1] = 1
	if resp, _ := e.do(t, "PUT", "/v1/files/big.bin", io.NopCloser(bytes.NewReader(payload)), token); resp.StatusCode != http.StatusNoContent || resp.Header.Get("ETag") != "" {
		t.Fatalf("large PUT = %d etag %q", resp.StatusCode, resp.Header.Get("ETag"))
	}
	if fi, err := os.Stat(big); err != nil || fi.Size() != int64(len(payload)) {
		t.Fatalf("incomplete upload: %v, %v", fi, err)
	}
	bigTag := sha256.Sum256(payload)
	if resp, _ := e.do(t, "PUT", "/v1/files/big.bin?ifMatch="+hex.EncodeToString(bigTag[:]), strings.NewReader("x"), token); resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("ifMatch on a file over MaxHashedFile = %d", resp.StatusCode)
	}
	for _, q := range []string{
		"ifMatch=" + strings.ToUpper(tag),
		"ifMatch=" + tag[:63],
		"ifMatch=" + `"` + tag + `"`,
		"ifMatch=" + tag + "&ifNoneMatch=*",
		"ifNoneMatch=x",
	} {
		if resp, _ := e.do(t, "PUT", "/v1/files/config.yml?"+q, strings.NewReader("bad"), token); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("PUT ?%s = %d, want 400", q, resp.StatusCode)
		}
	}
	if got, _ := os.ReadFile(file); string(got) != "a: 2\n" {
		t.Errorf("file after refused writes = %q", got)
	}

	// ifNoneMatch=* writes only where nothing is.
	resp, _ = e.do(t, "PUT", "/v1/files/new/file.txt?ifNoneMatch=*", strings.NewReader(""), token)
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("ETag") != etagOf(nil) {
		t.Errorf("ifNoneMatch on a missing file = %d etag %q", resp.StatusCode, resp.Header.Get("ETag"))
	}
	if err := os.Mkdir(filepath.Join(e.data, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(e.data, "dangling")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"config.yml", "dir", "dangling"} {
		if resp, _ := e.do(t, "PUT", "/v1/files/"+p+"?ifNoneMatch=*", strings.NewReader("x"), token); resp.StatusCode != http.StatusPreconditionFailed {
			t.Errorf("ifNoneMatch on %s = %d, want 412", p, resp.StatusCode)
		}
	}
	if fi, err := os.Lstat(filepath.Join(e.data, "dangling")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("dangling link replaced: %v", err)
	}
	if got, _ := os.ReadFile(file); string(got) != "a: 2\n" {
		t.Errorf("file after ifNoneMatch = %q", got)
	}
	noTemp(t, e.data)
	// An unconditional write still answers its version.
	if resp, _ := e.do(t, "PUT", "/v1/files/config.yml", strings.NewReader("b\n"), token); resp.StatusCode != http.StatusNoContent || resp.Header.Get("ETag") != etagOf([]byte("b\n")) {
		t.Errorf("unconditional = %d etag %q", resp.StatusCode, resp.Header.Get("ETag"))
	}
}

// The precondition holds under the volume's write lock: a write landing
// after the body is copied but before the lock is taken still fails it.
func TestPutConditionUnderLock(t *testing.T) {
	e := newEnv(t)
	file := filepath.Join(e.data, "config.yml")
	old := []byte("a: 1\n")
	if err := os.WriteFile(file, old, 0o644); err != nil {
		t.Fatal(err)
	}
	e.server.beforeUpdate = func() {
		if err := os.WriteFile(file, []byte("theirs\n"), 0o644); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(filepath.Join(e.data, "fresh.txt"), []byte("theirs\n"), 0o644); err != nil {
			t.Error(err)
		}
	}
	if resp, _ := e.do(t, "PUT", "/v1/files/config.yml?ifMatch="+strings.Trim(etagOf(old), `"`), strings.NewReader("mine\n"), token); resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("ifMatch with a write before the lock = %d, want 412", resp.StatusCode)
	}
	if resp, _ := e.do(t, "PUT", "/v1/files/fresh.txt?ifNoneMatch=*", strings.NewReader("mine\n"), token); resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("ifNoneMatch with a write before the lock = %d, want 412", resp.StatusCode)
	}
	for _, f := range []string{file, filepath.Join(e.data, "fresh.txt")} {
		if got, _ := os.ReadFile(f); string(got) != "theirs\n" {
			t.Errorf("%s = %q", f, got)
		}
	}
	e.server.beforeUpdate = e.server.Data.Freeze
	if resp, _ := e.do(t, "PUT", "/v1/files/config.yml", strings.NewReader("mine"), token); resp.StatusCode != http.StatusConflict {
		t.Errorf("freeze during upload = %d, want 409", resp.StatusCode)
	}
	if got, _ := os.ReadFile(file); string(got) != "theirs\n" {
		t.Errorf("file after freeze = %q", got)
	}
	noTemp(t, e.data)
}

func TestFileOps(t *testing.T) {
	e := newEnv(t)
	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(e.data, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(e.data, name))
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		return string(b)
	}
	exists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(e.data, name))
		return err == nil
	}
	post := func(q string) int {
		t.Helper()
		resp, _ := e.do(t, "POST", "/v1/files/"+q, nil, token)
		return resp.StatusCode
	}

	// mkdir
	if code := post("a/b/c?op=mkdir"); code != 204 {
		t.Errorf("mkdir = %d", code)
	}
	if fi, err := os.Stat(filepath.Join(e.data, "a/b/c")); err != nil || !fi.IsDir() {
		t.Errorf("a/b/c: %v", err)
	}
	write("file.txt", "x")
	for _, q := range []string{"a/b/c?op=mkdir", "file.txt?op=mkdir"} {
		if code := post(q); code != 409 {
			t.Errorf("POST %s over something = %d, want 409", q, code)
		}
	}
	if code := post("file.txt/sub?op=mkdir"); code != 409 {
		t.Errorf("mkdir under a file = %d, want 409", code)
	}
	if err := os.Mkdir(filepath.Join(e.data, ".qumine"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".qumine", filepath.Join(e.data, "state")); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{".qumine/x?op=mkdir", "state/x?op=mkdir"} {
		if code := post(q); code != 403 {
			t.Errorf("POST %s = %d, want 403", q, code)
		}
	}
	for _, q := range []string{"?op=mkdir", "?op=rename&to=x"} {
		if code := post(q); code != 400 {
			t.Errorf("POST at the root %s = %d, want 400", q, code)
		}
	}
	for _, q := range []string{"x", "x?op=", "x?op=chmod", "file.txt?op=rename", "file.txt?op=rename&to="} {
		if code := post(q); code != 400 {
			t.Errorf("POST %s = %d, want 400", q, code)
		}
	}
	// Rejected before ServeMux, also with a valid path.
	for _, q := range []string{"file.txt?op=rename&to=../x", "file.txt?op=rename&to=a//b", "file.txt?op=rename&to=/abs"} {
		if code := e.raw(t, "POST", "/v1/files/"+q, token); code != 400 {
			t.Errorf("POST %s = %d, want 400", q, code)
		}
		if code := e.raw(t, "POST", "/v1/files/"+q, "bad"); code != 401 {
			t.Errorf("unauthenticated POST %s = %d, want 401", q, code)
		}
	}
	if read("file.txt") != "x" {
		t.Error("file.txt changed")
	}

	// rename
	if code := post("file.txt?op=rename&to=renamed.txt"); code != 204 || exists("file.txt") || read("renamed.txt") != "x" {
		t.Errorf("rename a file = %d", code)
	}
	write("dir/one/two.yml", "2")
	if code := post("dir?op=rename&to=new/parent/dir2"); code != 204 || exists("dir") || read("new/parent/dir2/one/two.yml") != "2" {
		t.Errorf("move a directory into a new parent = %d", code)
	}
	write("taken.txt", "t")
	for _, to := range []string{"taken.txt", "a"} {
		if code := post("renamed.txt?op=rename&to=" + to); code != 409 {
			t.Errorf("rename onto %s = %d, want 409", to, code)
		}
	}
	if read("taken.txt") != "t" || read("renamed.txt") != "x" {
		t.Error("rename overwrote")
	}
	if code := post("new?op=rename&to=new/parent/inside"); code != 409 {
		t.Errorf("move a folder into itself = %d, want 409", code)
	}
	// Into itself through a link: only rename(2) can tell.
	if err := os.Symlink("new/parent", filepath.Join(e.data, "alias")); err != nil {
		t.Fatal(err)
	}
	if resp, b := e.do(t, "POST", "/v1/files/new?op=rename&to=alias/inside", nil, token); resp.StatusCode != http.StatusConflict ||
		!strings.Contains(string(b), "into itself") || !exists("new/parent/dir2/one/two.yml") {
		t.Errorf("move a folder into itself through a link = %d %s", resp.StatusCode, b)
	}
	if code := post("missing?op=rename&to=elsewhere"); code != 404 {
		t.Errorf("rename a missing file = %d, want 404", code)
	}
	write(".qumine/addons.json", "{}")
	for _, q := range []string{".qumine/addons.json?op=rename&to=x.json", "renamed.txt?op=rename&to=.qumine/restoring",
		"renamed.txt?op=rename&to=state/restoring", "state/addons.json?op=rename&to=x.json"} {
		if code := post(q); code != 403 {
			t.Errorf("POST %s = %d, want 403", q, code)
		}
	}
	if exists(".qumine/restoring") || read(".qumine/addons.json") != "{}" {
		t.Error(".qumine changed")
	}
	// A symbolic link is renamed, not what it points to.
	if code := post("state?op=rename&to=state-link"); code != 204 {
		t.Errorf("rename a link = %d", code)
	}
	if target, err := os.Readlink(filepath.Join(e.data, "state-link")); err != nil || target != ".qumine" || read(".qumine/addons.json") != "{}" {
		t.Errorf("renamed link: %q %v", target, err)
	}
	// Frozen: no writes.
	e.server.Data.Freeze()
	for _, q := range []string{"frozen?op=mkdir", "renamed.txt?op=rename&to=frozen.txt"} {
		if code := post(q); code != 409 {
			t.Errorf("POST %s while frozen = %d, want 409", q, code)
		}
	}
	e.server.Data.Thaw()
	if exists("frozen") || exists("frozen.txt") {
		t.Error("written while frozen")
	}
}

func TestListingMarks(t *testing.T) {
	e := newEnv(t)
	for name, content := range map[string]string{
		".qumine/addons.json":  `{"installed":[{"kind":"plugin","name":"A","path":"plugins/A.jar","checksum":"x"}]}`,
		".qumine/modpack.json": `{"files":[{"path":"mods/m.jar","sha512":"x"}],"overrides":[{"path":"config/c.toml","sha256":"x"}]}`,
		"plugins/A.jar":        "a",
		"plugins/mine.jar":     "b",
		"mods/m.jar":           "m",
		"config/c.toml":        "c",
	} {
		p := filepath.Join(e.data, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	marks := func(dir string) map[string]string {
		t.Helper()
		resp, body := e.do(t, "GET", "/v1/files/"+dir, nil, token)
		var list []agentv1.FileInfo
		if err := json.Unmarshal(body, &list); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("list %s = %d %s", dir, resp.StatusCode, body)
		}
		out := map[string]string{}
		for _, f := range list {
			out[f.Name] = f.Managed
		}
		return out
	}
	if m := marks("plugins"); m["A.jar"] != "addon" || m["mine.jar"] != "" {
		t.Errorf("plugins = %v", m)
	}
	if m := marks("mods"); m["m.jar"] != "modpack" {
		t.Errorf("mods = %v", m)
	}
	if m := marks("config"); m["c.toml"] != "" {
		t.Errorf("an override is marked: %v", m)
	}
	if m := marks(""); m["plugins"] != "" || m["mods"] != "" {
		t.Errorf("root = %v", m)
	}
	// A corrupt state file costs its marks, not the listing.
	if err := os.WriteFile(filepath.Join(e.data, ".qumine/addons.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if m := marks("plugins"); m["A.jar"] != "" || len(m) != 2 {
		t.Errorf("plugins with a corrupt addons.json = %v", m)
	}
	if m := marks("mods"); m["m.jar"] != "modpack" {
		t.Errorf("mods with a corrupt addons.json = %v", m)
	}
	if err := os.WriteFile(filepath.Join(e.data, ".qumine/modpack.json"), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if m := marks("mods"); m["m.jar"] != "" || len(m) != 1 {
		t.Errorf("mods with a corrupt modpack.json = %v", m)
	}
}
