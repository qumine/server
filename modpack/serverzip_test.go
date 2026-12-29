package modpack

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/fetch"
)

func serverZip(t testing.TB, entries ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for i := 0; i < len(entries); i += 2 {
		h := &zip.FileHeader{Name: entries[i], Method: zip.Deflate}
		if entries[i+1] == "symlink" {
			h.SetMode(os.ModeSymlink | 0o777)
		}
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(f, entries[i+1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPackRejectsLinkedParents(t *testing.T) {
	ctx := t.Context()
	r := newRepo(t)
	b := serverZip(t, "mods/a.jar", "mod", "config/level.dat", "override")
	spec := &runtimev1.Modpack{Format: runtimev1.ModpackServerZip, URL: r.put("pack.zip", b), Checksum: "sha512:" + sha512hex(b)}
	for _, link := range []string{"config", "mods", "cache/qumine/modpack"} {
		t.Run(link, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			level := filepath.Join(dir, "world/level.dat")
			write(t, level, "world")
			plan, err := s.Check(ctx, spec, fabric, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer plan.Close()
			if _, err := s.Preview(ctx, plan, nil); err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(dir, link)
			if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
				t.Fatal(err)
			}
			target, err := filepath.Rel(filepath.Dir(name), filepath.Dir(level))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, name); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Preview(ctx, plan, nil); err == nil {
				t.Error("volume check accepted linked destination")
			}
			_ = wantReason(t, s.Apply(ctx, plan), agentv1.ReasonModpackConflict)
			if read(t, level) != "world" || read(t, filepath.Join(dir, "mods/a.jar")) != "<missing>" {
				t.Fatal("failed install changed the volume")
			}
		})
	}
	t.Run("cached and uninstall", func(t *testing.T) {
		s, dir := newSyncer(t, r)
		if err := s.Sync(ctx, spec, fabric, nil); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(dir, "config"), filepath.Join(dir, "world")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("world", filepath.Join(dir, "config")); err != nil {
			t.Fatal(err)
		}
		if err := s.Sync(ctx, spec, fabric, nil); err == nil {
			t.Error("cached startup accepted redirected path")
		}
		_ = wantReason(t, s.Apply(ctx, nil), agentv1.ReasonModpackConflict)
		if read(t, filepath.Join(dir, "world/level.dat")) != "override" || read(t, filepath.Join(dir, "mods/a.jar")) != "mod" {
			t.Fatal("uninstall changed the volume")
		}
	})
}

func TestServerZip(t *testing.T) {
	ctx := t.Context()
	imports := t.TempDir()
	t.Setenv(runtimev1.EnvPackImports, imports)
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	pack := serverZip(t,
		"Pack/mods/a.jar", "jar-a",
		"Pack/mods/omit.jar", "omit",
		"Pack/config/a.toml", "source",
		"Pack/defaultconfigs/a.toml", "default",
		"Pack/kubejs/server_scripts/a.js", "script",
		"Pack/world/level.dat", "bad",
		"Pack/.qumine/software.json", "bad",
		"Pack/server.properties", "bad",
		"Pack/run.sh", "bad",
		"Pack/server.jar", "bad",
	)
	file := filepath.Join(imports, "server.zip")
	write(t, file, string(pack))
	spec := &runtimev1.Modpack{Format: runtimev1.ModpackServerZip, File: "server.zip", Checksum: "sha512:" + sha512hex(pack), Exclude: []string{"mods/omit*"}}
	check := &Syncer{}
	p, err := check.Check(ctx, spec, fabric, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.ServerFiles != 1 || p.Overrides != 3 || p.LoaderVersion != fabric.LoaderVersion {
		t.Fatalf("wrong server ZIP plan: %+v", p)
	}
	if _, err := check.Preview(ctx, p, nil); err != nil {
		t.Fatal(err)
	}
	_, err = check.Check(ctx, spec, fabric, func(p string) bool { return p == "mods/a.jar" })
	_ = wantReason(t, err, agentv1.ReasonModpackConflict)
	write(t, filepath.Join(dir, "world/level.dat"), "saved")
	// The checked ZIP is immutable even if the import mount changes.
	write(t, file, "different")
	if err := s.Apply(ctx, p); err != nil {
		t.Fatal(err)
	}
	assert := func(name, want string) {
		t.Helper()
		if got := read(t, filepath.Join(dir, name)); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{"mods/omit.jar", "server.properties", "server.jar", "run.sh", ".qumine/software.json"} {
		assert(name, "<missing>")
	}
	assert("mods/a.jar", "jar-a")
	assert("config/a.toml", "source")
	assert("defaultconfigs/a.toml", "default")
	assert("kubejs/server_scripts/a.js", "script")
	assert("world/level.dat", "saved")
	write(t, filepath.Join(dir, "config/a.toml"), "edited")
	syncPack := func() error { return s.Sync(ctx, spec, fabric, nil) }
	if err := syncPack(); err != nil {
		t.Fatal(err)
	}
	// A restore can lack both a mod and the disposable cache.
	for _, name := range []string{"mods/a.jar", "defaultconfigs/a.toml"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range cacheEntries(t, dir) {
		if err := os.Remove(filepath.Join(dir, cacheDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	err = syncPack()
	_ = wantReason(t, err, agentv1.ReasonModpackChecksumMismatch)
	// The reported value can be pasted into the configuration.
	if m, ok := errors.AsType[*fetch.MismatchError](err); !ok || m.Got != "sha512:"+sha512hex([]byte("different")) {
		t.Fatalf("mismatch = %v", err)
	}
	write(t, file, string(pack))
	if err := syncPack(); err != nil {
		t.Fatal(err)
	}
	assert("mods/a.jar", "jar-a")
	assert("config/a.toml", "edited")
	assert("defaultconfigs/a.toml", "<missing>")
	next := serverZip(t, "mods/b.jar", "jar-b", "config/a.toml", "changed")
	spec.File = ""
	spec.URL = r.put("server.zip", next)
	spec.Checksum = "sha512:" + sha512hex(next)
	write(t, filepath.Join(dir, "mods/b.jar"), "user")
	_ = wantReason(t, syncPack(), agentv1.ReasonModpackConflict)
	assert("mods/b.jar", "user")
	assert("mods/a.jar", "jar-a")
	if err := os.Remove(filepath.Join(dir, "mods/b.jar")); err != nil {
		t.Fatal(err)
	}
	if err := syncPack(); err != nil {
		t.Fatal(err)
	}
	assert("mods/a.jar", "<missing>")
	assert("mods/b.jar", "jar-b")
	assert("config/a.toml", "edited")
	assert("world/level.dat", "saved")
	hits := r.hits.Load()
	if err := syncPack(); err != nil || r.hits.Load() != hits {
		t.Fatalf("cached restart: %v", err)
	}
	if err := s.Sync(ctx, nil, fabric, nil); err != nil {
		t.Fatal(err)
	}
	assert("mods/b.jar", "<missing>")
	assert("config/a.toml", "edited")
	assert("world/level.dat", "saved")
}

// ServerPackCreator exports can arrive inside a second ZIP with a README.
// A root manifest here describes bundled content, not remote file IDs.
func TestServerPackCreatorWrapper(t *testing.T) {
	const metadata = `{"serverPackCreatorVersion":"8.1.2","minecraftVersion":"1.21.1","modloader":"Fabric","modloaderVersion":"0.16.10","files":["config\\a"]}`
	inner := serverZip(t,
		"manifest.json", metadata,
		"mods/example.jar", "mod",
		"datapacks/recipes.zip", "recipes",
		"local/kubejs/dev.json", "{}",
		"structures/active/house.rcst", "house",
		"resourcepacks/example.zip", "textures",
		"modernfix/structureCacheV1/cache.nbt", "generated",
	)
	wrap := func(b []byte) []byte { return serverZip(t, "readme.txt", "instructions", "Server pack.zip", string(b)) }
	b := wrap(inner)
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	spec := &runtimev1.Modpack{Format: runtimev1.ModpackServerZip, URL: r.put("wrapped.zip", b), Checksum: "sha512:" + sha512hex(b)}
	wrong := fabric
	wrong.LoaderVersion = "0.16.11"
	_ = wantReason(t, s.Sync(t.Context(), spec, wrong, nil), agentv1.ReasonModpackIncompatible)
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"mods/example.jar": "mod", "datapacks/recipes.zip": "recipes", "local/kubejs/dev.json": "{}",
		"structures/active/house.rcst": "house", "resourcepacks/example.zip": "textures",
		"modernfix/structureCacheV1/cache.nbt": "<missing>", "manifest.json": "<missing>", "readme.txt": "<missing>",
	} {
		if got := read(t, filepath.Join(dir, name)); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	double := wrap(b)
	spec.URL, spec.Checksum = r.put("nested.zip", double), "sha512:"+sha512hex(double)
	_ = wantReason(t, s.Sync(t.Context(), spec, fabric, nil), agentv1.ReasonModpackInvalid)
}

// A program that judges a pack relies on Embedded being exactly what Apply
// writes, also where the archive has other files with the same names around it.
func TestEmbeddedIsWhatApplyWrites(t *testing.T) {
	inner := serverZip(t, "Server/mods/a.jar", "right", "Server/config/a.toml", "right", "Server/run.sh", "left out")
	decoy := []string{"__MACOSX/mods/a.jar", "wrong", "__MACOSX/config/a.toml", "wrong"}
	for name, entries := range map[string][]string{
		"flat":                    {"copy/mods/a.jar", "wrong", "copy/config/a.toml", "wrong", "mods/a.jar", "right", "config/a.toml", "right"},
		"in a folder":             append([]string{"Pack/mods/a.jar", "right", "Pack/config/a.toml", "right"}, decoy...),
		"wrapped":                 {"readme.txt", "", "server.zip", string(inner)},
		"wrapped after metadata":  append(slices.Clone(decoy), "server.zip", string(inner)),
		"wrapped before metadata": append([]string{"server.zip", string(inner)}, decoy...),
	} {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t)
			s, dir := newSyncer(t, r)
			b := serverZip(t, entries...)
			spec := &runtimev1.Modpack{Format: runtimev1.ModpackServerZip, URL: r.put("server.zip", b), Checksum: "sha512:" + sha512hex(b)}
			p, err := s.Check(t.Context(), spec, fabric, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			got := map[string]string{}
			for name, f := range p.Embedded() {
				rc, err := f.Open()
				if err != nil {
					t.Fatal(err)
				}
				content, err := io.ReadAll(rc)
				if err != nil {
					t.Fatal(err)
				}
				rc.Close()
				got[name] = string(content)
			}
			if want := map[string]string{"mods/a.jar": "right", "config/a.toml": "right"}; !maps.Equal(got, want) {
				t.Fatalf("embedded %q, want %q", got, want)
			}
			if err := s.Apply(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			for name, content := range got {
				if written := read(t, filepath.Join(dir, name)); written != content {
					t.Errorf("%s = %q, embedded %q", name, written, content)
				}
			}
		})
	}
}

func TestServerZipRejectsUnsafeOrIncompletePacks(t *testing.T) {
	r := newRepo(t)
	s := Syncer{Downloader: fetch.Downloader{Client: r.srv.Client()}}
	for name, entries := range map[string][]string{
		"installer only":     {"install.sh", "installer", "config/settings", "value"},
		"client export":      {"manifest.json", `{"manifestType":"minecraftModpack"}`, "mods/a.jar", "data"},
		"ambiguous wrapper":  {"first.zip", string(serverZip(t, "mods/a.jar", "a")), "second.zip", string(serverZip(t, "mods/b.jar", "b"))},
		"escape":             {"mods/a.jar", "data", "config/../evil", "bad"},
		"absolute":           {"mods/a.jar", "data", "/config/file", "bad"},
		"symlink":            {"mods/a.jar", "data", "config/link", "symlink"},
		"duplicate":          {"mods/a.jar", "one", "mods/a.jar", "two"},
		"file as parent":     {"mods/a.jar", "data", "config/a", "one", "config/a/b", "two"},
		"oversized filename": {"mods/" + strings.Repeat("a", 252) + ".jar", "data"},
		"reserved parent":    {"world/mods/a.jar", "data"},
	} {
		t.Run(name, func(t *testing.T) {
			b := serverZip(t, entries...)
			spec := &runtimev1.Modpack{Format: runtimev1.ModpackServerZip, URL: r.put("bad.zip", b), Checksum: "sha512:" + sha512hex(b)}
			_, err := s.Check(t.Context(), spec, fabric, nil)
			_ = wantReason(t, err, agentv1.ReasonModpackInvalid)
		})
	}
}

func FuzzServerZip(f *testing.F) {
	f.Add(serverZip(f, "pack/mods/a.jar", "mod", "pack/config/settings", "abc"))
	f.Add(serverZip(f, "mods/a.jar", "mod", "../outside", "bad"))
	f.Add(serverZip(f, "wrapper.zip", string(serverZip(f, "mods/a.jar", "mod"))))
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 1<<20 {
			return
		}
		p := Plan{sw: fabric}
		defer p.Close()
		if err := p.readServerZip(t.Context(), bytes.NewReader(b), int64(len(b)), nil); err == nil {
			if p.ServerFiles == 0 || len(p.embedded) != p.ServerFiles {
				t.Fatal("invalid server ZIP plan")
			}
		}
	})
}
