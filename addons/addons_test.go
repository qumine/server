package addons

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
)

type repo struct {
	srv   *httptest.Server
	files map[string][]byte
	hits  atomic.Int32
	// With requested set, each download announces itself and waits for
	// release.
	requested chan string
	release   chan struct{}
}

func newRepo(t *testing.T, files map[string][]byte) *repo {
	r := &repo{files: files}
	r.srv = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.hits.Add(1)
		if r.requested != nil {
			r.requested <- req.URL.Path
			<-r.release
		}
		b, ok := r.files[strings.TrimPrefix(req.URL.Path, "/")]
		if !ok {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(b)
	}))
	return r
}

func sha256sum(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func sha512sum(b []byte) string {
	s := sha512.Sum512(b)
	return "sha512:" + hex.EncodeToString(s[:])
}

func (r *repo) addon(kind runtimev1.AddonKind, name, file, sum string) runtimev1.Addon {
	return runtimev1.Addon{Kind: kind, Name: name, URL: "https://cdn.example/" + file, Checksum: sum}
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

// write creates path with its parents.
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

func TestSyncInstallsUpdatesAndRemoves(t *testing.T) {
	v1, v2, dp := []byte("plugin v1"), []byte("plugin v2"), []byte("datapack")
	r := newRepo(t, map[string][]byte{"p1.jar": v1, "p2.jar": v2, "dp.zip": dp})
	s, dir := newSyncer(t, r)
	ctx := t.Context()

	list := []runtimev1.Addon{
		r.addon(runtimev1.AddonPlugin, "EssentialsX", "p1.jar", sha256sum(v1)),
		r.addon(runtimev1.AddonDatapack, "terralith", "dp.zip", sha512sum(dp)),
	}
	if err := s.Sync(ctx, list); err != nil {
		t.Fatal(err)
	}
	paths, err := InstalledPaths(s.Dir)
	if err != nil || !slices.Equal(paths, []string{"plugins/EssentialsX.jar", "world/datapacks/terralith.zip"}) {
		t.Errorf("installed paths = %v, %v", paths, err)
	}
	if got := read(t, filepath.Join(dir, "plugins/EssentialsX.jar")); got != "plugin v1" {
		t.Errorf("plugin = %q", got)
	}
	if got := read(t, filepath.Join(dir, "world/datapacks/terralith.zip")); got != "datapack" {
		t.Errorf("datapack = %q", got)
	}

	// A second sync with the same list downloads nothing.
	hits := r.hits.Load()
	if err := s.Sync(ctx, list); err != nil {
		t.Fatal(err)
	}
	if r.hits.Load() != hits {
		t.Error("re-downloaded unchanged addons")
	}

	// Someone deletes the plugin by hand: it is restored from cache.
	if err := os.Remove(filepath.Join(dir, "plugins/EssentialsX.jar")); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(ctx, list); err != nil {
		t.Fatal(err)
	}
	if r.hits.Load() != hits || read(t, filepath.Join(dir, "plugins/EssentialsX.jar")) != "plugin v1" {
		t.Error("not restored from the cache")
	}

	// Dropping a datapack must wait until the replacement plugin verifies.
	journal := filepath.Join(dir, datadir.StateDir, stateFile)
	before := read(t, journal)
	bad := r.addon(runtimev1.AddonPlugin, "EssentialsX", "p1.jar", sha256sum(v2))
	if ae, ok := errors.AsType[*Error](s.Sync(ctx, []runtimev1.Addon{bad})); !ok || ae.Reason != agentv1.ReasonAddonChecksumMismatch {
		t.Fatalf("failed update = %v", ae)
	}
	if read(t, filepath.Join(dir, "plugins/EssentialsX.jar")) != "plugin v1" ||
		read(t, filepath.Join(dir, "world/datapacks/terralith.zip")) != "datapack" ||
		read(t, journal) != before {
		t.Fatal("failed update changed installed addons or their journal")
	}

	// Retry with the correct download: replace the plugin and remove the datapack.
	list = []runtimev1.Addon{r.addon(runtimev1.AddonPlugin, "EssentialsX", "p2.jar", sha256sum(v2))}
	if err := s.Sync(ctx, list); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "plugins/EssentialsX.jar")); got != "plugin v2" {
		t.Errorf("updated plugin = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "world/datapacks/terralith.zip")); err == nil {
		t.Error("removed datapack still installed")
	}
	// The cache only keeps what is listed.
	entries, _ := os.ReadDir(filepath.Join(dir, cacheDir))
	if len(entries) != 1 {
		t.Errorf("cache = %v", entries)
	}

	// Everything removed.
	if err := s.Sync(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins/EssentialsX.jar")); err == nil {
		t.Error("plugin not uninstalled")
	}
	if paths, err := InstalledPaths(s.Dir); err != nil || len(paths) != 0 {
		t.Errorf("installed after removal = %v, %v", paths, err)
	}
	write(t, filepath.Join(dir, datadir.StateDir, stateFile), "{")
	if _, err := InstalledPaths(s.Dir); err == nil {
		t.Error("accepted a corrupt install record")
	}
}

func TestSyncCaseOnlyRename(t *testing.T) {
	body := []byte("plugin")
	r := newRepo(t, map[string][]byte{"plugin.jar": body})
	s, dir := newSyncer(t, r)
	a := r.addon(runtimev1.AddonPlugin, "EssentialsX", "plugin.jar", sha256sum(body))
	if err := s.Sync(t.Context(), []runtimev1.Addon{a}); err != nil {
		t.Fatal(err)
	}
	a.Name = "essentialsx"
	if err := s.Sync(t.Context(), []runtimev1.Addon{a}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "plugins/essentialsx.jar")); got != string(body) {
		t.Fatalf("renamed plugin = %q", got)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "plugins")); err != nil || len(entries) != 1 {
		t.Errorf("expected one plugin after rename, got %v, %v", entries, err)
	}
}

func TestSyncNeverTouchesUserFiles(t *testing.T) {
	jar, update := []byte("official"), []byte("official v2")
	r := newRepo(t, map[string][]byte{"a.jar": jar, "b.jar": update})
	s, dir := newSyncer(t, r)
	ctx := t.Context()
	write(t, filepath.Join(dir, "plugins/Uploaded.jar"), "uploaded")
	write(t, filepath.Join(dir, "plugins/Conflict.jar"), "a hand-made build")

	// A listed addon whose file someone uploaded with other content:
	// refused, the file stays.
	err := s.Sync(ctx, []runtimev1.Addon{r.addon(runtimev1.AddonPlugin, "Conflict", "a.jar", sha256sum(jar))})
	if ae, ok := errors.AsType[*Error](err); !ok || ae.Reason != agentv1.ReasonAddonConflict {
		t.Fatalf("err = %v", err)
	}
	if got := read(t, filepath.Join(dir, "plugins/Conflict.jar")); got != "a hand-made build" {
		t.Errorf("user file overwritten: %q", got)
	}

	// Installed by the runtime, then modified by hand, then
	// dropped from the list: the modified file is kept.
	if err := s.Sync(ctx, []runtimev1.Addon{r.addon(runtimev1.AddonPlugin, "Mine", "a.jar", sha256sum(jar))}); err != nil {
		t.Fatal(err)
	}
	next := []runtimev1.Addon{r.addon(runtimev1.AddonPlugin, "Mine", "b.jar", sha256sum(update))}
	check := func() error {
		return Check(ctx, s.Downloader, runtimev1.Software{}, next, s.Dir, nil, nil)
	}
	if err := check(); err != nil {
		t.Fatalf("preflight of managed update: %v", err)
	}
	write(t, filepath.Join(dir, "plugins/Mine.jar"), "patched by hand")
	if ae, ok := errors.AsType[*Error](check()); !ok || ae.Reason != agentv1.ReasonAddonConflict {
		t.Fatalf("preflight of modified file: %v", ae)
	}
	// An update of the modified addon is refused too.
	err = s.Sync(ctx, next)
	if ae, ok := errors.AsType[*Error](err); !ok || ae.Reason != agentv1.ReasonAddonConflict {
		t.Fatalf("update over a modified file: err = %v", err)
	}
	if got := read(t, filepath.Join(dir, "plugins/Mine.jar")); got != "patched by hand" {
		t.Errorf("modified file overwritten: %q", got)
	}
	if err := s.Sync(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "plugins/Mine.jar")); got != "patched by hand" {
		t.Errorf("modified file removed: %q", got)
	}
	if got := read(t, filepath.Join(dir, "plugins/Uploaded.jar")); got != "uploaded" {
		t.Errorf("unrelated upload touched: %q", got)
	}
}

// A removal that fails keeps the file the runtime's, so a later sync
// retries it. A file that cannot be read was not changed by hand.
func TestSyncRetriesFailedRemovals(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores permissions")
	}
	jar := []byte("plugin")
	r := newRepo(t, map[string][]byte{"a.jar": jar})
	for _, c := range []struct {
		name string
		path string // made read-only, or unreadable
		mode os.FileMode
	}{
		{"read-only folder", "plugins", 0o555}, // like an imported read-only folder
		{"unreadable file", "plugins/Mine.jar", 0o200},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			ctx := t.Context()
			if err := s.Sync(ctx, []runtimev1.Addon{r.addon(runtimev1.AddonPlugin, "Mine", "a.jar", sha256sum(jar))}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, c.path)
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, c.mode); err != nil {
				t.Fatal(err)
			}
			// Restore directory permissions even if the sync assertion fails.
			if fi.IsDir() {
				t.Cleanup(func() { _ = os.Chmod(path, fi.Mode()) })
			}
			if err := s.Sync(ctx, nil); err == nil || !strings.Contains(err.Error(), "plugins/Mine.jar") {
				t.Fatalf("err = %v", err)
			}
			if err := os.Chmod(path, fi.Mode()); err != nil {
				t.Fatal(err)
			}
			if err := s.Sync(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if got := read(t, filepath.Join(dir, "plugins/Mine.jar")); got != "<missing>" {
				t.Errorf("plugin = %q, want it removed", got)
			}
		})
	}
}

// Files change while addons download: the destination is checked again
// right before the install.
func TestSyncChecksDestinationAtInstall(t *testing.T) {
	v1, v2, fresh, late, same := []byte("plugin v1"), []byte("plugin v2"), []byte("fresh"), []byte("late"), []byte("same")
	r := newRepo(t, map[string][]byte{"v1.jar": v1, "v2.jar": v2, "fresh.jar": fresh, "late.jar": late, "same.jar": same})
	s, dir := newSyncer(t, r)
	ctx := t.Context()
	mine := r.addon(runtimev1.AddonPlugin, "Mine", "v1.jar", sha256sum(v1))
	if err := s.Sync(ctx, []runtimev1.Addon{mine}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "plugins/Same.jar"), string(same)) // uploaded before it was listed
	r.requested, r.release = make(chan string), make(chan struct{})
	for _, c := range []struct {
		name    string
		list    []runtimev1.Addon
		changed string // written while the last addon downloads
	}{
		// Mine stays listed, so the next row replaces a recorded file.
		{"uploaded where nothing was", []runtimev1.Addon{mine, r.addon(runtimev1.AddonPlugin, "Fresh", "fresh.jar", sha256sum(fresh))}, "Fresh"},
		{"installed file changed by hand", []runtimev1.Addon{r.addon(runtimev1.AddonPlugin, "Mine", "v2.jar", sha256sum(v2))}, "Mine"},
		{"matching file changed", []runtimev1.Addon{
			r.addon(runtimev1.AddonPlugin, "Same", "same.jar", sha256sum(same)),
			r.addon(runtimev1.AddonPlugin, "Late", "late.jar", sha256sum(late)),
		}, "Same"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(dir, "plugins", c.changed+".jar")
			errc := make(chan error, 1)
			go func() { errc <- s.Sync(ctx, c.list) }()
			<-r.requested
			write(t, path, "uploaded during the download")
			r.release <- struct{}{}
			err := <-errc
			if ae, ok := errors.AsType[*Error](err); !ok || ae.Reason != agentv1.ReasonAddonConflict {
				t.Fatalf("err = %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "plugins/Late.jar")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("installed Late despite a conflict: %v", err)
			}
			if got := read(t, path); got != "uploaded during the download" {
				t.Errorf("file = %q", got)
			}
		})
	}
}

// A failed batch keeps what it installed recorded as the runtime's own.
func TestSyncRecordsEachInstall(t *testing.T) {
	v1, v2, dp := []byte("plugin v1"), []byte("plugin v2"), []byte("datapack")
	r := newRepo(t, map[string][]byte{"v1.jar": v1, "v2.jar": v2, "dp.zip": dp})
	s, dir := newSyncer(t, r)
	ctx := t.Context()
	before := []runtimev1.Addon{r.addon(runtimev1.AddonPlugin, "Mine", "v1.jar", sha256sum(v1))}
	if err := s.Sync(ctx, before); err != nil {
		t.Fatal(err)
	}
	// The datapack cannot be installed: world/datapacks is a file.
	write(t, filepath.Join(dir, "world/datapacks"), "not a directory")
	err := s.Sync(ctx, []runtimev1.Addon{
		r.addon(runtimev1.AddonPlugin, "Mine", "v2.jar", sha256sum(v2)),
		r.addon(runtimev1.AddonDatapack, "dp", "dp.zip", sha256sum(dp)),
	})
	if err == nil || read(t, filepath.Join(dir, "plugins/Mine.jar")) != "plugin v2" {
		t.Fatalf("err = %v, plugin %q", err, read(t, filepath.Join(dir, "plugins/Mine.jar")))
	}
	// Going back to the previous list replaces the runtime's own file.
	if err := s.Sync(ctx, before); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "plugins/Mine.jar")); got != "plugin v1" {
		t.Errorf("plugin = %q", got)
	}
}

// A folder linking out of the volume fails the sync instead of being
// written or pruned through.
func TestSyncStaysInsideTheVolume(t *testing.T) {
	jar := []byte("plugin")
	r := newRepo(t, map[string][]byte{"a.jar": jar})
	for _, link := range []string{"plugins", "cache"} {
		t.Run(link, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			outside := t.TempDir()
			write(t, filepath.Join(outside, "qumine/addons/other"), "not the runtime's")
			if err := os.Symlink(outside, filepath.Join(dir, link)); err != nil {
				t.Fatal(err)
			}
			if err := s.Sync(t.Context(), []runtimev1.Addon{r.addon(runtimev1.AddonPlugin, "A", "a.jar", sha256sum(jar))}); err == nil {
				t.Error("synced through a link out of the data directory")
			}
			var files []string
			if err := filepath.WalkDir(outside, func(p string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !d.IsDir() {
					files = append(files, strings.TrimPrefix(p, outside+"/"))
				}
				return nil
			}); err != nil {
				t.Error(err)
			}
			if got := strings.Join(files, ","); got != "qumine/addons/other" {
				t.Errorf("outside the data directory: %s", got)
			}
		})
	}
}

// A link inside the volume can point the cache at the world. Pruning must
// not follow it, and the server must still start.
func TestSyncNeverPrunesThroughALink(t *testing.T) {
	jar := []byte("plugin")
	r := newRepo(t, map[string][]byte{"a.jar": jar})
	addon := r.addon(runtimev1.AddonPlugin, "A", "a.jar", sha256sum(jar))
	for link, target := range map[string]string{
		"cache": "world", "cache/qumine": "../world", "cache/qumine/addons": "../../world",
	} {
		t.Run(link, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			kept := []string{"world/level.dat", "world/region/r.0.0.mca", "world/addons/a", "world/qumine/addons/a"}
			for _, name := range kept {
				write(t, filepath.Join(dir, name), "world")
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, link)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
				t.Fatal(err)
			}
			for _, list := range [][]runtimev1.Addon{nil, {addon}, nil} {
				if err := s.Sync(t.Context(), list); err != nil {
					t.Fatal(err)
				}
				for _, name := range kept {
					if read(t, filepath.Join(dir, name)) != "world" {
						t.Errorf("%d addons: %s is gone", len(list), name)
					}
				}
			}
		})
	}
}

func TestSyncChecksumMismatchAndDownloadErrors(t *testing.T) {
	r := newRepo(t, map[string][]byte{"a.jar": []byte("tampered")})
	s, dir := newSyncer(t, r)
	err := s.Sync(t.Context(), []runtimev1.Addon{r.addon(runtimev1.AddonPlugin, "A", "a.jar", sha256sum([]byte("expected")))})
	if ae, ok := errors.AsType[*Error](err); !ok || ae.Reason != agentv1.ReasonAddonChecksumMismatch {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins/A.jar")); err == nil {
		t.Error("installed a file with a wrong checksum")
	}
	entries, _ := os.ReadDir(filepath.Join(dir, cacheDir))
	if len(entries) != 0 {
		t.Errorf("cache keeps a bad download: %v", entries)
	}

	err = s.Sync(t.Context(), []runtimev1.Addon{r.addon(runtimev1.AddonPlugin, "B", "missing.jar", sha256sum([]byte("x")))})
	if ae, ok := errors.AsType[*Error](err); !ok || ae.Reason != agentv1.ReasonAddonDownloadFailed || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v", err)
	}
}

func TestAddonPathStaysInside(t *testing.T) {
	for _, bad := range []string{"", "..", "../x", "a/b", `a\b`, ".hidden"} {
		if _, err := addonPath(runtimev1.Addon{Kind: runtimev1.AddonPlugin, Name: bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// jar returns a zip with the named files; MANIFEST.MF gets its value as
// content, the rest "{}".
func jar(t *testing.T, names ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, n := range names {
		content := "{}"
		if name, value, ok := strings.Cut(n, "="); ok {
			n, content = name, value
		}
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, content)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestSyncRefusesModsForTheOtherLoader(t *testing.T) {
	other := jar(t, "META-INF/neoforge.mods.toml", "fabric.mod.json")
	manifest := "META-INF/MANIFEST.MF=Manifest-Version: 1.0\r\nFMLModType: GAMELIBRARY\r\n"
	for _, c := range []struct {
		name     string
		software runtimev1.SoftwareType
		jar      []byte
		want     string // "" when accepted
	}{
		{"quilt and neoforge jar on fabric", runtimev1.SoftwareFabric, jar(t, "quilt.mod.json", "META-INF/neoforge.mods.toml"), ""},
		{"library jar on fabric", runtimev1.SoftwareFabric, jar(t, "com/example/Lib.class"), ""},
		{"neoforge mod on fabric", runtimev1.SoftwareFabric, jar(t, "META-INF/neoforge.mods.toml"), "a NeoForge or Forge mod"},
		{"forge mod on fabric", runtimev1.SoftwareFabric, jar(t, "META-INF/mods.toml"), "a NeoForge or Forge mod"},
		{"neoforge mod on neoforge", runtimev1.SoftwareNeoForge, jar(t, "META-INF/neoforge.mods.toml"), ""},
		{"forge-style mod on neoforge", runtimev1.SoftwareNeoForge, jar(t, "META-INF/mods.toml"), ""},
		{"multi-loader jar on neoforge", runtimev1.SoftwareNeoForge, jar(t, "fabric.mod.json", "META-INF/mods.toml"), ""},
		{"neoforge library with a fabric.mod.json", runtimev1.SoftwareNeoForge, jar(t, "fabric.mod.json", manifest), ""},
		{"fabric mod on neoforge", runtimev1.SoftwareNeoForge, jar(t, "fabric.mod.json", "META-INF/MANIFEST.MF=Manifest-Version: 1.0\r\n"), "a Fabric mod"},
		{"loader newer than the pack", runtimev1.SoftwareFabric, jar(t, `fabric.mod.json={"depends":{"minecraft":"1.21.x","fabricloader":">=0.19.5"}}`), "requires Fabric Loader >=0.19.5"},
		{"compatible alternative", runtimev1.SoftwareFabric, jar(t, `fabric.mod.json={"depends":{"minecraft":["1.19.x","~1.21"],"fabricloader":">=0.18 <0.19"}}`), ""},
		{"unknown alternative left to Fabric", runtimev1.SoftwareFabric, jar(t, `fabric.mod.json={"depends":{"minecraft":["1.19.x","1.21.1-beta"]}}`), ""},
		{"explicit break", runtimev1.SoftwareFabric, jar(t, `fabric.mod.json={"breaks":{"minecraft":"1.21.x"}}`), "incompatible with Minecraft 1.21.x"},
		{"not a zip on fabric", runtimev1.SoftwareFabric, []byte("<html>not found</html>"), "is not a jar"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRepo(t, map[string][]byte{"mod.jar": c.jar, "other.jar": other})
			s, dir := newSyncer(t, r)
			s.Software = c.software
			s.GameVersion, s.LoaderVersion = "1.21.1", "0.18.2"
			selected := []runtimev1.Addon{
				r.addon(runtimev1.AddonMod, "other", "other.jar", sha256sum(other)),
				r.addon(runtimev1.AddonMod, "mod", "mod.jar", sha256sum(c.jar)),
			}
			check := Check(t.Context(), s.Downloader, runtimev1.Software{Type: c.software, Version: "1.21.1", LoaderVersion: "0.18.2"}, selected, nil, nil, nil)
			if (c.want == "") != (check == nil) || check != nil && !strings.Contains(check.Error(), c.want) {
				t.Fatalf("volume-free check: %v, want %q", check, c.want)
			}
			err := s.Sync(t.Context(), selected)
			if c.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if ae, ok := errors.AsType[*Error](err); !ok || ae.Reason != agentv1.ReasonAddonIncompatible || ae.Addon != "mod" ||
				!strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), string(c.software)) {
				t.Fatalf("err = %v, want %s with %q", err, agentv1.ReasonAddonIncompatible, c.want)
			}
			// Refused before anything is installed.
			for _, f := range []string{"mods/mod.jar", "mods/other.jar"} {
				if _, err := os.Stat(filepath.Join(dir, f)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s installed: %v", f, err)
				}
			}
		})
	}
}

// The same file uploaded by hand is adopted only if the loader can load
// it.
func TestSyncChecksAnInstalledMod(t *testing.T) {
	neo := jar(t, "META-INF/neoforge.mods.toml")
	r := newRepo(t, map[string][]byte{"neo.jar": neo})
	s, dir := newSyncer(t, r)
	s.Software = runtimev1.SoftwareFabric
	write(t, filepath.Join(dir, "mods/neo.jar"), string(neo))
	err := s.Sync(t.Context(), []runtimev1.Addon{r.addon(runtimev1.AddonMod, "neo", "neo.jar", sha256sum(neo))})
	if ae, ok := errors.AsType[*Error](err); !ok || ae.Reason != agentv1.ReasonAddonIncompatible {
		t.Fatalf("err = %v", err)
	}
	if r.hits.Load() != 0 {
		t.Errorf("downloaded a file already in place")
	}
}
