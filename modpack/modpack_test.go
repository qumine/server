package modpack

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/modpack/mrpack"
)

// repo serves files by path, on any https host.
type repo struct {
	srv   *httptest.Server
	mu    sync.Mutex
	files map[string][]byte
	hits  atomic.Int32
	// onRequest, when set, runs before a request is served.
	onRequest func(path string)
}

func newRepo(t *testing.T) *repo {
	r := &repo{files: map[string][]byte{}}
	r.srv = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.hits.Add(1)
		if r.onRequest != nil {
			r.onRequest(req.URL.Path)
		}
		if req.URL.Path == "/redirect-to-http" {
			http.Redirect(w, req, "http://cdn.example/f/plain", http.StatusFound)
			return
		}
		r.mu.Lock()
		b, ok := r.files[req.URL.Path]
		r.mu.Unlock()
		if !ok {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(b)
	}))
	return r
}

// put serves b and returns its URL.
func (r *repo) put(name string, b []byte) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files["/"+name] = b
	return "https://cdn.example/" + name
}

func sha512hex(b []byte) string {
	s := sha512.Sum512(b)
	return hex.EncodeToString(s[:])
}

// pf is a file of a test pack's index.
type pf struct {
	path string
	body string
	env  string   // "" leaves env out
	urls []string // nil: one URL serving body
	size int64    // -1: len(body)
}

func file(path, body string) pf { return pf{path: path, body: body, size: -1} }

type packDef struct {
	loader, loaderVersion, game string
	files                       []pf
	entries                     map[string]string // zip entries besides the index
}

// build writes the pack, serving its files, and returns the spec of a
// served copy.
func (r *repo) build(t *testing.T, d packDef) *runtimev1.Modpack {
	t.Helper()
	b := r.zip(t, d)
	name := fmt.Sprintf("packs/%s.mrpack", sha512hex(b)[:16])
	return &runtimev1.Modpack{URL: r.put(name, b), Checksum: "sha512:" + sha512hex(b)}
}

func (r *repo) zip(t *testing.T, d packDef) []byte {
	t.Helper()
	if d.loader == "" {
		d.loader = "fabric-loader"
	}
	if d.loaderVersion == "" {
		d.loaderVersion = "0.16.10"
	}
	if d.game == "" {
		d.game = "1.21.1"
	}
	var files []map[string]any
	for _, f := range d.files {
		urls := f.urls
		if urls == nil {
			urls = []string{r.put("f/"+sha512hex([]byte(f.body)), []byte(f.body))}
		}
		size := f.size
		if size < 0 {
			size = int64(len(f.body))
		}
		m := map[string]any{
			"path": f.path, "hashes": map[string]string{"sha512": sha512hex([]byte(f.body))},
			"downloads": urls, "fileSize": size,
		}
		if f.env != "" {
			m["env"] = map[string]string{"client": "required", "server": f.env}
		}
		files = append(files, m)
	}
	if files == nil {
		files = []map[string]any{}
	}
	ix, err := json.Marshal(map[string]any{
		"formatVersion": 1, "game": "minecraft", "versionId": "v", "name": "Test Pack", "files": files,
		"dependencies": map[string]string{"minecraft": d.game, d.loader: d.loaderVersion},
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create(mrpack.IndexName)
	_, _ = w.Write(ix)
	for _, n := range slices.Sorted(maps.Keys(d.entries)) {
		w, _ := zw.Create(n)
		_, _ = io.WriteString(w, d.entries[n])
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

var fabric = Software{Type: runtimev1.SoftwareFabric, Version: "1.21.1", LoaderVersion: "0.16.10"}

func (s *Syncer) Sync(ctx context.Context, spec *runtimev1.Modpack, sw Software, owned func(string) bool) error {
	plan, err := s.Check(ctx, spec, sw, owned)
	if err != nil {
		return err
	}
	defer plan.Close()
	if err := s.Apply(ctx, plan); err != nil {
		return err
	}
	return s.AddLibraries(ctx, plan, nil)
}

func newSyncer(t *testing.T, r *repo) (*Syncer, string) {
	dir := t.TempDir()
	d, err := datadir.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return &Syncer{Dir: d, Downloader: fetch.Downloader{Client: r.srv.Client()}}, dir
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func loadState(t *testing.T, dir string) state {
	t.Helper()
	var st state
	b, err := os.ReadFile(filepath.Join(dir, datadir.StateDir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func cacheEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Join(dir, cacheDir))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func wantReason(t *testing.T, err error, reason string) *Error {
	t.Helper()
	me, ok := errors.AsType[*Error](err)
	if !ok || me.Reason != reason {
		t.Fatalf("err = %v, want reason %s", err, reason)
	}
	return me
}

func countVerify(t *testing.T) *atomic.Int32 {
	var n atomic.Int32
	orig := verify
	verify = func(root *os.Root, p string, sum fetch.Checksum) (bool, error) {
		n.Add(1)
		return orig(root, p, sum)
	}
	t.Cleanup(func() { verify = orig })
	return &n
}

func TestSyncFreshInstall(t *testing.T) {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	spec := r.build(t, packDef{
		files: []pf{
			file("mods/a.jar", "mod a"),
			{path: "mods/optional.jar", body: "optional", env: "optional", size: -1},
			{path: "mods/client.jar", body: "client only", env: "unsupported", size: -1},
			file("server.properties", "motd=from the pack"),
			file("config/same.toml", "same content"),
		},
		entries: map[string]string{
			"overrides/config/a.toml":              "common",
			"server-overrides/config/a.toml":       "server",
			"overrides/config/b.toml":              "b",
			"overrides/world/level.dat":            "a world",
			"overrides/world/datapacks/d.zip":      "datapack",
			"overrides/eula.txt":                   "eula=true",
			"client-overrides/options.txt":         "client",
			"overrides/kubejs/server_scripts/x.js": "x",
		},
	})
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"mods/a.jar":                 "mod a",
		"mods/optional.jar":          "optional",
		"mods/client.jar":            "<missing>",
		"server.properties":          "<missing>",
		"config/same.toml":           "same content",
		"config/a.toml":              "server",
		"config/b.toml":              "b",
		"world/level.dat":            "<missing>",
		"world/datapacks/d.zip":      "datapack",
		"eula.txt":                   "<missing>",
		"options.txt":                "<missing>",
		"kubejs/server_scripts/x.js": "x",
	} {
		if got := read(t, filepath.Join(dir, p)); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".qumine/modpack-replaced")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a fresh install saved originals: %v", err)
	}
	st := loadState(t, dir)
	if st.Pack != spec.Checksum || st.Name != "Test Pack" || st.VersionID != "v" || st.Software != "Fabric 1.21.1" {
		t.Errorf("state = %+v", st)
	}
	files := paths(st.Files, func(f fileRec) string { return f.Path })
	if want := []string{"mods/a.jar", "mods/optional.jar", "config/same.toml"}; !slices.Equal(files, want) {
		t.Errorf("state files = %q", files)
	}
	if st.Files[0].SHA512 != sha512hex([]byte("mod a")) || st.Files[0].Size != 5 || st.Files[0].MTime.IsZero() || len(st.Files[0].URLs) != 1 {
		t.Errorf("state file = %+v", st.Files[0])
	}
	ovs := paths(st.Overrides, func(o overrideRec) string { return o.Path })
	if want := []string{"config/a.toml", "config/b.toml", "kubejs/server_scripts/x.js", "world/datapacks/d.zip"}; !slices.Equal(ovs, want) {
		t.Errorf("state overrides = %q", ovs)
	}
	// The cache keeps the pack's files and nothing else, not the pack.
	if got := cacheEntries(t, dir); len(got) != 3 {
		t.Errorf("cache = %q", got)
	}
}

func TestSyncFastPath(t *testing.T) {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	spec := r.build(t, packDef{
		files:   []pf{file("mods/a.jar", "mod a"), file("mods/b.jar", "mod b")},
		entries: map[string]string{"overrides/config/a.toml": "config"},
	})
	ctx := t.Context()
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	hashes := countVerify(t)
	hits := r.hits.Load()
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if r.hits.Load() != hits || hashes.Load() != 0 {
		t.Errorf("fast path: %d requests, %d full hashes", r.hits.Load()-hits, hashes.Load())
	}

	// The same content with a new time is hashed once, then known again.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "mods/a.jar"), later, later); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if r.hits.Load() != hits || hashes.Load() != 1 {
		t.Errorf("touched file: %d requests, %d full hashes", r.hits.Load()-hits, hashes.Load())
	}

	// An override changed by hand is no business of the fast path.
	write(t, filepath.Join(dir, "config/a.toml"), "edited")
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}

	// A pack file changed by hand is a conflict.
	write(t, filepath.Join(dir, "mods/b.jar"), "patched")
	_ = wantReason(t, s.Sync(ctx, spec, fabric, nil), agentv1.ReasonModpackConflict)
	if got := read(t, filepath.Join(dir, "mods/b.jar")); got != "patched" {
		t.Errorf("b = %q", got)
	}
}

func TestSyncFastPathRestoresMissingFiles(t *testing.T) {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	spec := r.build(t, packDef{
		files:   []pf{file("mods/a.jar", "mod a")},
		entries: map[string]string{"overrides/config/a.toml": "config"},
	})
	ctx := t.Context()
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	hits := r.hits.Load()
	os.Remove(filepath.Join(dir, "mods/a.jar"))
	os.Remove(filepath.Join(dir, "config/a.toml"))
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "mods/a.jar")); got != "mod a" || r.hits.Load() != hits {
		t.Errorf("from the cache: a = %q after %d requests", got, r.hits.Load()-hits)
	}
	if got := read(t, filepath.Join(dir, "config/a.toml")); got != "<missing>" {
		t.Errorf("override restored: %q", got)
	}
	// Without the cache, from its recorded URL.
	os.Remove(filepath.Join(dir, "mods/a.jar"))
	os.RemoveAll(filepath.Join(dir, "cache"))
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "mods/a.jar")); got != "mod a" || r.hits.Load() != hits+1 {
		t.Errorf("downloaded: a = %q after %d requests", got, r.hits.Load()-hits)
	}
	// And the next start knows it again.
	hashes := countVerify(t)
	if err := s.Sync(ctx, spec, fabric, nil); err != nil || hashes.Load() != 0 {
		t.Errorf("err = %v, %d full hashes", err, hashes.Load())
	}
}

func TestSyncUpdate(t *testing.T) {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	ctx := t.Context()
	v1 := r.build(t, packDef{
		files: []pf{file("mods/a.jar", "a v1"), file("mods/b.jar", "b"), file("kubejs/scripts/x.js", "x")},
		entries: map[string]string{
			"overrides/config/c.toml": "c v1",
			"overrides/config/d.toml": "d v1",
			"overrides/config/e.toml": "e",
			"overrides/config/f.toml": "f",
		},
	})
	if err := s.Sync(ctx, v1, fabric, nil); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "config/d.toml"), "d edited")
	write(t, filepath.Join(dir, "config/f.toml"), "f edited")
	write(t, filepath.Join(dir, "kubejs/mine.js"), "the user's")
	v2 := r.build(t, packDef{
		files: []pf{file("mods/a.jar", "a v2")},
		entries: map[string]string{
			"overrides/config/c.toml": "c v2",
			"overrides/config/d.toml": "d v2",
		},
	})
	if err := s.Sync(ctx, v2, fabric, nil); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"mods/a.jar":          "a v2",       // replaced
		"mods/b.jar":          "<missing>",  // dropped
		"kubejs/scripts/x.js": "<missing>",  // dropped
		"kubejs/mine.js":      "the user's", // never the runtime's
		"config/c.toml":       "c v2",       // updated
		"config/d.toml":       "d edited",   // edited, kept
		"config/e.toml":       "<missing>",  // dropped
		"config/f.toml":       "f edited",   // dropped but edited, kept
	} {
		if got := read(t, filepath.Join(dir, p)); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "kubejs/scripts")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("emptied folder kept: %v", err)
	}
	st := loadState(t, dir)
	if st.Pack != v2.Checksum {
		t.Errorf("pack = %q", st.Pack)
	}
	var kept []string
	for _, o := range st.Overrides {
		if o.Kept {
			kept = append(kept, o.Path)
		}
	}
	if ovs := paths(st.Overrides, func(o overrideRec) string { return o.Path }); !slices.Equal(ovs, []string{"config/c.toml", "config/d.toml"}) || !slices.Equal(kept, []string{"config/d.toml"}) {
		t.Errorf("overrides = %q, kept %q", ovs, kept)
	}
	if got := cacheEntries(t, dir); !slices.Equal(got, []string{"sha512-" + sha512hex([]byte("a v2"))}) {
		t.Errorf("cache = %q", got)
	}

	// Going back keeps the edited override and replaces the rest again.
	if err := s.Sync(ctx, v1, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if a, d := read(t, filepath.Join(dir, "mods/a.jar")), read(t, filepath.Join(dir, "config/d.toml")); a != "a v1" || d != "d edited" {
		t.Errorf("back to v1: a = %q, d = %q", a, d)
	}
	// f.toml was the user's once dropped: v1's override replaces it,
	// keeping a copy.
	if got := read(t, filepath.Join(dir, ".qumine/modpack-replaced", strings.TrimPrefix(v1.Checksum, "sha512:")[:12], "config/f.toml")); got != "f edited" {
		t.Errorf("copy of f = %q", got)
	}
}

func TestSyncReplacesUnownedOverrideTargets(t *testing.T) {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	write(t, filepath.Join(dir, "config/gen.toml"), "written by the mod")
	write(t, filepath.Join(dir, "config/equal.toml"), "same")
	spec := r.build(t, packDef{entries: map[string]string{
		"overrides/config/gen.toml":   "the pack's",
		"overrides/config/equal.toml": "same",
	}})
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(".qumine/modpack-replaced", strings.TrimPrefix(spec.Checksum, "sha512:")[:12], "config/gen.toml")
	if got, savedContent := read(t, filepath.Join(dir, "config/gen.toml")), read(t, filepath.Join(dir, saved)); got != "the pack's" || savedContent != "written by the mod" {
		t.Errorf("gen = %q, copy = %q", got, savedContent)
	}
	st := loadState(t, dir)
	if len(st.Replaced) != 1 || st.Replaced[0] != (replacedRec{Path: "config/gen.toml", SavedAs: saved}) {
		t.Errorf("replaced = %+v", st.Replaced)
	}
	if len(st.Overrides) != 2 {
		t.Errorf("overrides = %+v", st.Overrides)
	}
	// Uninstalling removes the adopted file too, and keeps the copy.
	if err := s.Sync(t.Context(), nil, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "config/equal.toml")); got != "<missing>" {
		t.Errorf("equal = %q", got)
	}
	if got := read(t, filepath.Join(dir, saved)); got != "written by the mod" {
		t.Errorf("copy = %q", got)
	}
	// Installing the same pack again saves other content beside the first
	// copy, and content it already saved only once.
	numbered := strings.Replace(saved, "/config/", "-2/config/", 1)
	for range 2 {
		write(t, filepath.Join(dir, "config/gen.toml"), "regenerated")
		if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
			t.Fatal(err)
		}
		if st := loadState(t, dir); len(st.Replaced) != 1 || st.Replaced[0].SavedAs != numbered {
			t.Errorf("replaced again = %+v", st.Replaced)
		}
		if err := s.Sync(t.Context(), nil, fabric, nil); err != nil {
			t.Fatal(err)
		}
	}
	if first, second := read(t, filepath.Join(dir, saved)), read(t, filepath.Join(dir, numbered)); first != "written by the mod" || second != "regenerated" {
		t.Errorf("copies = %q, %q", first, second)
	}
	if copies, _ := os.ReadDir(filepath.Join(dir, replacedDir)); len(copies) != 2 {
		t.Errorf("copies = %v", copies)
	}
}

func TestSyncConflicts(t *testing.T) {
	r := newRepo(t)
	def := packDef{
		files:   []pf{file("mods/a.jar", "mod a")},
		entries: map[string]string{"overrides/config/a.toml": "config"},
	}
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, s *Syncer, dir string) func(string) bool
		path  string
		left  string // the file at path afterwards
	}{
		{"pack file owned by an addon", func(_ *testing.T, _ *Syncer, _ string) func(string) bool {
			return func(p string) bool { return p == "mods/a.jar" }
		}, "mods/a.jar", "<missing>"},
		{"override owned by an addon", func(_ *testing.T, _ *Syncer, _ string) func(string) bool {
			return func(p string) bool { return p == "config/a.toml" }
		}, "config/a.toml", "<missing>"},
		{"pack file uploaded by the user", func(t *testing.T, _ *Syncer, dir string) func(string) bool {
			write(t, filepath.Join(dir, "mods/a.jar"), "uploaded")
			return nil
		}, "mods/a.jar", "uploaded"},
		{"pack file changed by hand", func(t *testing.T, s *Syncer, dir string) func(string) bool {
			old := r.build(t, packDef{files: []pf{file("mods/a.jar", "old")}})
			if err := s.Sync(t.Context(), old, fabric, nil); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, "mods/a.jar"), "patched")
			return nil
		}, "mods/a.jar", "patched"},
		{"pack file is a folder", func(t *testing.T, _ *Syncer, dir string) func(string) bool {
			write(t, filepath.Join(dir, "mods/a.jar/x"), "x")
			return nil
		}, "mods/a.jar/x", "x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			owned := c.setup(t, s, dir)
			me := wantReason(t, s.Sync(t.Context(), r.build(t, def), fabric, owned), agentv1.ReasonModpackConflict)
			if me.Path == "" || !strings.HasPrefix(c.path, me.Path) {
				t.Errorf("path = %q", me.Path)
			}
			if got := read(t, filepath.Join(dir, c.path)); got != c.left {
				t.Errorf("%s = %q", c.path, got)
			}
		})
	}

	// A user file with the pack's content is adopted, and removed with
	// the pack.
	s, dir := newSyncer(t, r)
	write(t, filepath.Join(dir, "mods/a.jar"), "mod a")
	if err := s.Sync(t.Context(), r.build(t, def), fabric, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(t.Context(), nil, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "mods/a.jar")); got != "<missing>" {
		t.Errorf("adopted file = %q", got)
	}
}

func TestSyncDownloadFailures(t *testing.T) {
	r := newRepo(t)
	good := r.build(t, packDef{files: []pf{file("mods/a.jar", "mod a")}})
	notZip := []byte("not a zip")
	for _, c := range []struct {
		name   string
		spec   *runtimev1.Modpack
		reason string
	}{
		{"pack checksum mismatch", &runtimev1.Modpack{URL: good.URL, Checksum: "sha512:" + sha512hex([]byte("other"))}, agentv1.ReasonModpackChecksumMismatch},
		{"pack missing", &runtimev1.Modpack{URL: "https://cdn.example/nope.mrpack", Checksum: good.Checksum}, agentv1.ReasonModpackDownloadFailed},
		{"pack not a zip", &runtimev1.Modpack{URL: r.put("bad.mrpack", notZip), Checksum: "sha512:" + sha512hex(notZip)}, agentv1.ReasonModpackInvalid},
		{"bad checksum", &runtimev1.Modpack{URL: good.URL, Checksum: "md5:00"}, agentv1.ReasonModpackInvalid},
		{"file checksum mismatch", r.build(t, packDef{files: []pf{{path: "mods/a.jar", body: "mod a", urls: []string{r.put("tampered.jar", []byte("mod b"))}, size: -1}}}), agentv1.ReasonModpackChecksumMismatch},
		{"file missing everywhere", r.build(t, packDef{files: []pf{{path: "mods/a.jar", body: "mod a", urls: []string{"https://cdn.example/x", "https://mirror.example/y"}, size: -1}}}), agentv1.ReasonModpackDownloadFailed},
		{"file far larger than declared", r.build(t, packDef{files: []pf{{path: "mods/a.jar", body: strings.Repeat("a", 64<<10+4), size: 3}}}), agentv1.ReasonModpackInvalid},
		{"other file, larger than declared", r.build(t, packDef{files: []pf{{path: "mods/a.jar", body: "mod a", urls: []string{r.put("larger.jar", []byte("mod bb"))}, size: 3}}}), agentv1.ReasonModpackChecksumMismatch},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			_ = wantReason(t, s.Sync(t.Context(), c.spec, fabric, nil), c.reason)
			if got := read(t, filepath.Join(dir, "mods/a.jar")); got != "<missing>" {
				t.Errorf("installed: %q", got)
			}
			for _, e := range cacheEntries(t, dir) {
				if !strings.HasPrefix(e, ".download-") {
					t.Errorf("cache keeps %s", e)
				}
			}
		})
	}
}

func TestSyncMirrorFallback(t *testing.T) {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	body := []byte("mod a")
	spec := r.build(t, packDef{files: []pf{{path: "mods/a.jar", body: "mod a", size: -1,
		urls: []string{"https://gone.example/a.jar", r.put("mirror/a.jar", body)}}}})
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "mods/a.jar")); got != "mod a" {
		t.Errorf("a = %q", got)
	}
}

// fetch.HTTPClient refuses a redirect from https to http.
func TestSyncRefusesRedirectToHTTP(t *testing.T) {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	c := *fetch.HTTPClient()
	c.Transport = r.srv.Client().Transport
	s.Downloader.Client = &c
	r.put("f/plain", []byte("mod a"))
	spec := r.build(t, packDef{files: []pf{{path: "mods/a.jar", body: "mod a", size: -1, urls: []string{"https://cdn.example/redirect-to-http"}}}})
	me := wantReason(t, s.Sync(t.Context(), spec, fabric, nil), agentv1.ReasonModpackDownloadFailed)
	if !strings.Contains(me.Error(), "non-https") {
		t.Errorf("err = %v", me)
	}
	if got := read(t, filepath.Join(dir, "mods/a.jar")); got != "<missing>" {
		t.Errorf("a = %q", got)
	}
}

// lyingOverridePack returns a pack whose one override declares fewer
// bytes than it holds.
func lyingOverridePack(t *testing.T) []byte {
	ix := []byte(`{"formatVersion":1,"game":"minecraft","files":[],"dependencies":{"minecraft":"1.21.1","fabric-loader":"0.16.10"}}`)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create(mrpack.IndexName)
	_, _ = w.Write(ix)
	data := []byte("much more than two bytes")
	w, err := zw.CreateRaw(&zip.FileHeader{Name: "overrides/config/a.toml", Method: zip.Store,
		CRC32: crc32.ChecksumIEEE(data), CompressedSize64: uint64(len(data)), UncompressedSize64: 2})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(data)
	zw.Close()
	return buf.Bytes()
}

func TestSyncByteCaps(t *testing.T) {
	r := newRepo(t)
	t.Run("lying override size", func(t *testing.T) {
		s, dir := newSyncer(t, r)
		b := lyingOverridePack(t)
		spec := &runtimev1.Modpack{URL: r.put("lying.mrpack", b), Checksum: "sha512:" + sha512hex(b)}
		_ = wantReason(t, s.Sync(t.Context(), spec, fabric, nil), agentv1.ReasonModpackInvalid)
		if got := read(t, filepath.Join(dir, "config/a.toml")); got != "<missing>" {
			t.Errorf("a = %q", got)
		}
	})
	t.Run("corrupt override", func(t *testing.T) {
		s, dir := newSyncer(t, r)
		b := r.zip(t, packDef{entries: map[string]string{"overrides/config/a.toml": "config"}})
		zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
		if err != nil {
			t.Fatal(err)
		}
		at, err := zr.File[1].DataOffset()
		if err != nil {
			t.Fatal(err)
		}
		b[at] = 0xff // no such deflate block type
		spec := &runtimev1.Modpack{URL: r.put("corrupt.mrpack", b), Checksum: "sha512:" + sha512hex(b)}
		if me := wantReason(t, s.Sync(t.Context(), spec, fabric, nil), agentv1.ReasonModpackInvalid); me.Path != "config/a.toml" {
			t.Errorf("path = %q", me.Path)
		}
		// A check compares the override with an existing file.
		write(t, filepath.Join(dir, "config/a.toml"), "mine")
		plan, err := s.Check(t.Context(), spec, fabric, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer plan.Close()
		_, err = s.Preview(t.Context(), plan, nil)
		_ = wantReason(t, err, agentv1.ReasonModpackInvalid)
	})
	t.Run("not enough space", func(t *testing.T) {
		s, dir := newSyncer(t, r)
		spec := r.build(t, packDef{
			files:   []pf{file("mods/a.jar", strings.Repeat("a", 60))},
			entries: map[string]string{"overrides/config/a.toml": strings.Repeat("c", 40)},
		})
		// 100 bytes needed: 104 free is not enough once 5% is kept.
		s.FreeBytes = func() int64 { return 104 }
		hits := r.hits.Load()
		me := wantReason(t, s.Sync(t.Context(), spec, fabric, nil), agentv1.ReasonModpackInvalid)
		if !strings.Contains(me.Error(), "100 bytes") || r.hits.Load() != hits+1 {
			t.Errorf("err = %v after %d requests", me, r.hits.Load()-hits)
		}
		if got := read(t, filepath.Join(dir, "mods/a.jar")); got != "<missing>" {
			t.Errorf("a = %q", got)
		}
		s.FreeBytes = func() int64 { return 105 }
		if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
			t.Fatal(err)
		}
		// An update counts only what is new.
		s.FreeBytes = func() int64 { return 10 }
		v2 := r.build(t, packDef{files: []pf{file("mods/a.jar", strings.Repeat("a", 60)), file("mods/b.jar", "b")}})
		if err := s.Sync(t.Context(), v2, fabric, nil); err != nil {
			t.Fatal(err)
		}
	})
}

// The format gives sizes for progress bars, and packs get them wrong. The
// checksum decides, and the space is counted by what files really take.
func TestSyncWrongSizes(t *testing.T) {
	r := newRepo(t)
	spec := r.build(t, packDef{files: []pf{
		{path: "mods/larger.jar", body: strings.Repeat("a", 60), size: 10},
		{path: "mods/larger2.jar", body: strings.Repeat("b", 60), size: 10},
		{path: "mods/smaller.jar", body: "c", size: 20},
	}})
	s, dir := newSyncer(t, r)
	// The pack says 40 bytes and takes 121, of 95% of what is free.
	s.FreeBytes = func() int64 { return 126 }
	_ = wantReason(t, s.Sync(t.Context(), spec, fabric, nil), agentv1.ReasonModpackInvalid)
	if got := read(t, filepath.Join(dir, "mods/larger.jar")); got != "<missing>" {
		t.Errorf("larger = %q", got)
	}
	s, dir = newSyncer(t, r)
	s.FreeBytes = func() int64 { return 128 }
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "mods/larger.jar")); len(got) != 60 {
		t.Errorf("larger = %q", got)
	}
	// The record holds the real size, which a repair is limited to.
	if err := os.Remove(filepath.Join(dir, "mods/larger.jar")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, cacheDir)); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	// The check of an upgrade agrees with the start.
	s.Dir = nil
	plan, err := s.Check(t.Context(), spec, fabric, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	if _, err := s.Preview(t.Context(), plan, nil); err != nil {
		t.Error(err)
	}
}

func TestSyncIncompatible(t *testing.T) {
	r := newRepo(t)
	for _, c := range []struct {
		name string
		def  packDef
	}{
		{"NeoForge pack on Fabric", packDef{loader: "neoforge", loaderVersion: "21.1.77"}},
		{"other game version", packDef{game: "1.20.1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := newSyncer(t, r)
			_ = wantReason(t, s.Sync(t.Context(), r.build(t, c.def), fabric, nil), agentv1.ReasonModpackIncompatible)
		})
	}

	// An upgrade must not invalidate the previous install on a mismatch.
	s, dir := newSyncer(t, r)
	spec := r.build(t, packDef{files: []pf{file("mods/a.jar", "a")}})
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	prior := read(t, filepath.Join(dir, datadir.StateDir, stateFile))
	bad := r.build(t, packDef{loaderVersion: "0.15.0", files: []pf{file("mods/a.jar", "different")}})
	_ = wantReason(t, s.Sync(t.Context(), bad, fabric, nil), agentv1.ReasonModpackIncompatible)
	changed := fabric
	changed.LoaderVersion = "0.16.11"
	hits := r.hits.Load()
	_ = wantReason(t, s.Sync(t.Context(), spec, changed, nil), agentv1.ReasonModpackIncompatible)
	if r.hits.Load() != hits || read(t, filepath.Join(dir, datadir.StateDir, stateFile)) != prior {
		t.Fatal("changed loader bypassed preflight or mutated installed metadata")
	}
	// An unavailable required file must block the check and the real update.
	// No pending dependency can displace a previously working install.
	missing := r.build(t, packDef{files: []pf{file("mods/a.jar", "new"), {path: "mods/required.jar", body: "required", urls: []string{"https://cdn.example/gone"}, size: -1}}})
	plan, err := s.Check(t.Context(), missing, fabric, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	_, err = s.Preview(t.Context(), plan, nil)
	_ = wantReason(t, err, agentv1.ReasonModpackDownloadFailed)
	_ = wantReason(t, s.Apply(t.Context(), plan), agentv1.ReasonModpackDownloadFailed)
	if read(t, filepath.Join(dir, datadir.StateDir, stateFile)) != prior || read(t, filepath.Join(dir, "mods/a.jar")) != "a" {
		t.Fatal("failed preflight displaced the running pack")
	}
	// The same pack after a software change is checked again.
	_ = wantReason(t, s.Sync(t.Context(), spec, Software{Type: runtimev1.SoftwareNeoForge, Version: "1.21.1"}, nil), agentv1.ReasonModpackIncompatible)
	if got := read(t, filepath.Join(dir, "mods/a.jar")); got != "a" {
		t.Errorf("a = %q", got)
	}
}

func TestSyncExcludeAddedLater(t *testing.T) {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	ctx := t.Context()
	spec := r.build(t, packDef{
		files:   []pf{file("mods/a.jar", "a"), file("mods/journeymap-1.0.jar", "jm")},
		entries: map[string]string{"overrides/config/xaero/minimap.toml": "x", "overrides/config/keep.toml": "k"},
	})
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	spec.Exclude = []string{"mods/journeymap-*.jar", "config/xaero"}
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"mods/a.jar":                "a",
		"mods/journeymap-1.0.jar":   "<missing>",
		"config/xaero/minimap.toml": "<missing>",
		"config/keep.toml":          "k",
	} {
		if got := read(t, filepath.Join(dir, p)); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if st := loadState(t, dir); !slices.Equal(st.Exclude, []string{"config/xaero", "mods/journeymap-*.jar"}) {
		t.Errorf("exclude = %q", st.Exclude)
	}
}

// A sync that fails after installing some files keeps them the runtime's
// own and resumes; the pack counts as applied only at the end.
func TestSyncResumesAfterAnInterruption(t *testing.T) {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	ctx := t.Context()
	spec := r.build(t, packDef{files: []pf{file("mods/a.jar", "a"), file("blocked/b.jar", "b"), file("mods/c.jar", "c")}})
	// While b downloads, a file appears where its folder goes.
	r.onRequest = func(p string) {
		if p == "/f/"+sha512hex([]byte("b")) {
			write(t, filepath.Join(dir, "blocked"), "in the way")
		}
	}
	if err := s.Sync(ctx, spec, fabric, nil); err == nil {
		t.Fatal("no error")
	}
	r.onRequest = nil
	st := loadState(t, dir)
	if st.Pack != "" || !slices.Equal(paths(st.Files, func(f fileRec) string { return f.Path }), []string{"mods/a.jar"}) {
		t.Fatalf("state = %+v", st)
	}
	os.Remove(filepath.Join(dir, "blocked"))
	hits := r.hits.Load()
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if r.hits.Load() != hits+1 { // only the pack
		t.Errorf("%d requests", r.hits.Load()-hits)
	}
	for p, want := range map[string]string{"mods/a.jar": "a", "blocked/b.jar": "b", "mods/c.jar": "c"} {
		if got := read(t, filepath.Join(dir, p)); got != want {
			t.Errorf("%s = %q", p, got)
		}
	}
	if st := loadState(t, dir); st.Pack != spec.Checksum || len(st.Files) != 3 {
		t.Errorf("state = %+v", st)
	}

	// An update interrupted the same way, then the old pack again: the
	// old pack is applied whole, not taken as already there.
	v2 := r.build(t, packDef{files: []pf{file("mods/a.jar", "a v2"), file("blocked/b.jar", "b v2")}})
	r.onRequest = func(p string) {
		if p == "/f/"+sha512hex([]byte("b v2")) {
			os.RemoveAll(filepath.Join(dir, "blocked"))
			write(t, filepath.Join(dir, "blocked"), "in the way")
		}
	}
	if err := s.Sync(ctx, v2, fabric, nil); err == nil {
		t.Fatal("no error")
	}
	r.onRequest = nil
	if got := read(t, filepath.Join(dir, "mods/a.jar")); got != "a v2" {
		t.Fatalf("a = %q", got)
	}
	os.Remove(filepath.Join(dir, "blocked"))
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{"mods/a.jar": "a", "blocked/b.jar": "b", "mods/c.jar": "c"} {
		if got := read(t, filepath.Join(dir, p)); got != want {
			t.Errorf("back to v1: %s = %q", p, got)
		}
	}
}

// A killed install leaves its staged files behind. The next start removes
// them, also when that pack is no longer wanted.
func TestSyncRemovesLeftovers(t *testing.T) {
	r := newRepo(t)
	ctx := t.Context()
	leftovers := func(dir string) (found []string) {
		t.Helper()
		if err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
			if strings.HasPrefix(filepath.Base(p), tempPrefix) {
				found = append(found, strings.TrimPrefix(p, dir+"/"))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return found
	}
	s, dir := newSyncer(t, r)
	write(t, filepath.Join(dir, "config/.modpack-notes"), "the user's")
	old := r.build(t, packDef{files: []pf{file("mods/old.jar", "old")}})
	if err := s.Sync(ctx, old, fabric, nil); err != nil {
		t.Fatal(err)
	}
	spec := r.build(t, packDef{
		files:   []pf{file("mods/a.jar", "a")},
		entries: map[string]string{"overrides/config/a.toml": "a", "overrides/kubejs/x/b.js": "b"},
	})
	// The overrides are staged once a mod downloads. A copy of the volume
	// from then is what a kill leaves.
	var killed []string
	r.onRequest = func(p string) {
		if p == "/f/"+sha512hex([]byte("a")) {
			for range 3 {
				image := t.TempDir()
				if err := os.CopyFS(image, os.DirFS(dir)); err != nil {
					t.Error(err)
				}
				killed = append(killed, image)
			}
		}
	}
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	r.onRequest = nil
	for i, next := range []*runtimev1.Modpack{spec, old, nil} {
		image := killed[i]
		if got := leftovers(image); len(got) != 3 {
			t.Fatalf("staged = %q", got)
		}
		d, err := datadir.Open(image)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		s := &Syncer{Dir: d, Downloader: s.Downloader}
		if err := s.Sync(ctx, next, fabric, nil); err != nil {
			t.Fatal(err)
		}
		if got := leftovers(image); !slices.Equal(got, []string{"config/.modpack-notes"}) {
			t.Errorf("start %d leaves %q", i, got)
		}
		if st := loadState(t, image); len(st.Staging) != 0 {
			t.Errorf("start %d still records %q", i, st.Staging)
		}
	}
	// Earlier versions did not record where they staged.
	write(t, filepath.Join(dir, "config/.modpack-ABCDEFGHIJKLMNOPQRSTUVWXYZ"), "staged")
	if err := s.Sync(ctx, spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if got := leftovers(dir); !slices.Equal(got, []string{"config/.modpack-notes"}) {
		t.Errorf("a cached start leaves %q", got)
	}
}

// Extracting an override stops at the running cap.
func TestExtractCapsBytes(t *testing.T) {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("overrides/config/a.toml")
	_, _ = io.WriteString(w, "ten bytes!")
	zw.Close()
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	o := override{rel: "config/a.toml", f: zr.File[0]}
	_, _, _, err = s.extract(o, 9, nil)
	_ = wantReason(t, err, agentv1.ReasonModpackInvalid)
	if entries, _ := os.ReadDir(filepath.Join(dir, "config")); len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
	tmp, _, n, err := s.extract(o, 10, nil)
	if err != nil || n != 10 || read(t, filepath.Join(dir, tmp)) != "ten bytes!" {
		t.Errorf("extract at the cap: %q, %d, %v", tmp, n, err)
	}
}

// Files change while the pack downloads: each destination is checked
// again under the volume's lock, which file-manager writes take too.
func TestSyncChecksDestinationAtInstall(t *testing.T) {
	r := newRepo(t)
	ctx := t.Context()
	for _, c := range []struct {
		name   string
		before []pf // installed first
	}{
		{"uploaded where nothing was", nil},
		{"installed file changed by hand", []pf{file("mods/a.jar", "old")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			if c.before != nil {
				if err := s.Sync(ctx, r.build(t, packDef{files: c.before}), fabric, nil); err != nil {
					t.Fatal(err)
				}
			}
			spec := r.build(t, packDef{files: []pf{file("mods/a.jar", "new")}})
			r.onRequest = func(p string) {
				if p == "/f/"+sha512hex([]byte("new")) {
					// A file-manager write, under the volume's lock.
					if err := s.Dir.Update(func() error {
						write(t, filepath.Join(dir, "mods/a.jar"), "uploaded during the download")
						return nil
					}); err != nil {
						t.Error(err)
					}
				}
			}
			defer func() { r.onRequest = nil }()
			_ = wantReason(t, s.Sync(ctx, spec, fabric, nil), agentv1.ReasonModpackConflict)
			if got := read(t, filepath.Join(dir, "mods/a.jar")); got != "uploaded during the download" {
				t.Errorf("file = %q", got)
			}
		})
	}
}

// A folder linking out of the volume fails the sync instead of being
// written through.
func TestSyncStaysInsideTheVolume(t *testing.T) {
	r := newRepo(t)
	for _, link := range []string{"mods", "config", "cache"} {
		t.Run(link, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			outside := t.TempDir()
			if err := os.Symlink(outside, filepath.Join(dir, link)); err != nil {
				t.Fatal(err)
			}
			spec := r.build(t, packDef{
				files:   []pf{file("mods/a.jar", "a")},
				entries: map[string]string{"overrides/config/a.toml": "c"},
			})
			if err := s.Sync(t.Context(), spec, fabric, nil); err == nil {
				t.Error("synced through a link out of the data directory")
			}
			if entries, _ := os.ReadDir(outside); len(entries) != 0 {
				t.Errorf("outside the data directory: %v", entries)
			}
		})
	}
}

func TestIndexPaths(t *testing.T) {
	d, err := datadir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if paths, err := IndexPaths(d); err != nil || len(paths) != 0 {
		t.Errorf("without a state file = %v %v", paths, err)
	}
	st := state{
		Files:     []fileRec{{Path: "mods/a.jar"}, {Path: "mods/b.jar"}},
		Overrides: []overrideRec{{Path: "config/a.toml"}, {Path: "config/b.toml", Kept: true}},
	}
	if err := d.SaveState(stateFile, st); err != nil {
		t.Fatal(err)
	}
	// Overrides are safe to edit: not the index's.
	if paths, err := IndexPaths(d); err != nil || !slices.Equal(paths, []string{"mods/a.jar", "mods/b.jar"}) {
		t.Errorf("paths = %v %v", paths, err)
	}
	if err := os.WriteFile(filepath.Join(d.Path, datadir.StateDir, stateFile), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := IndexPaths(d); err == nil {
		t.Error("a corrupt state file is no error")
	}
}

// Forge loads the JARs under mods/, wherever a pack has them. Its other files,
// however many, are no mods.
func TestCountMods(t *testing.T) {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	if n, err := CountMods(s.Dir); n != 0 || err != nil {
		t.Errorf("without a pack: %d, %v", n, err)
	}
	spec := r.build(t, packDef{
		files:   []pf{file("mods/a.jar", "a"), file("mods/1.7.10/b.JAR", "b"), file("config/c.jar", "c"), file("resourcepacks/d.zip", "d"), file("mods/e.txt", "e")},
		entries: map[string]string{"overrides/mods/f.jar": "f", "overrides/mods/g.cfg": "g", "overrides/config/h.toml": "h"},
	})
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if n, err := CountMods(s.Dir); n != 3 || err != nil {
		t.Errorf("%d mods, want 3 (%v)", n, err)
	}
	// The owner may delete what an override brought. It stays deleted.
	if err := os.Remove(filepath.Join(dir, "mods/f.jar")); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if n, err := CountMods(s.Dir); n != 2 || err != nil {
		t.Errorf("%d mods after one was deleted, want 2 (%v)", n, err)
	}
}
