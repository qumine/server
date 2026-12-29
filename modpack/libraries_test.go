package modpack

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

// jar returns a mod JAR with the entries.
func jar(t *testing.T, entries map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range slices.Sorted(maps.Keys(entries)) {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, entries[n])
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func fabricMod(t *testing.T, id, more string) string {
	return jar(t, map[string]string{"fabric.mod.json": `{"schemaVersion":1,"id":"` + id + `","version":"1"` + more + `}`})
}

// client is a mod the pack marks as not for servers.
func client(path, body string) pf { return pf{path: path, body: body, env: "unsupported", size: -1} }

func installedMods(t *testing.T, dir string) string {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Join(dir, "mods"))
	var names []string
	for _, e := range entries {
		names = append(names, strings.TrimSuffix(e.Name(), ".jar"))
	}
	return strings.Join(names, " ")
}

// Packs mark a library as not for servers because its page on Modrinth says
// so, though a server mod requires it, such as Homestead's Athena.
func TestSyncRequiredMods(t *testing.T) {
	r := newRepo(t)
	toml := func(name, id, deps string) string {
		return jar(t, map[string]string{"META-INF/" + name: "modLoader=\"javafml\"\nloaderVersion=\"[1,)\"\n[[mods]]\nmodId=\"" + id + "\"\nversion=\"${file.jarVersion}\"\n" + deps})
	}
	athena, unused := client("mods/athena.jar", fabricMod(t, "athena", "")), client("mods/unused.jar", fabricMod(t, "unused", ""))
	chipped := file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":">=3","minecraft":"*"}`))
	forge := Software{Type: runtimev1.SoftwareForge, Version: "1.20.1", LoaderVersion: "47.4.0"}
	neoForge := Software{Type: runtimev1.SoftwareNeoForge, Version: "1.21.1", LoaderVersion: "21.1.77"}
	quilt := Software{Type: runtimev1.SoftwareQuilt, Version: "1.21.1", LoaderVersion: "0.26.0"}
	forgeLib, neoLib := toml("mods.toml", "lib", ""), toml("neoforge.mods.toml", "lib", "")
	for _, c := range []struct {
		name string
		sw   Software
		def  packDef
		want string
	}{
		{"required", fabric, packDef{files: []pf{chipped, athena, unused}}, "athena chipped"},
		{"not required", fabric, packDef{files: []pf{file("mods/a.jar", fabricMod(t, "a", `,"recommends":{"athena":"*"}`)), athena}}, "a"},
		{"required by a client mod", fabric, packDef{files: []pf{file("mods/a.jar", fabricMod(t, "a", `,"environment":"client","depends":{"athena":"*"}`)), athena}}, "a"},
		{"required by an override", fabric, packDef{files: []pf{athena}, entries: map[string]string{"overrides/mods/chipped.jar": chipped.body}}, "athena chipped"},
		{"required by a required one, under another name", fabric, packDef{files: []pf{chipped,
			client("mods/athena.jar", fabricMod(t, "athena-fabric", `,"provides":["athena"],"depends":{"lib":"*"}`)), client("mods/lib.jar", fabricMod(t, "lib", ""))}}, "athena chipped lib"},
		// Fabric switches a client mod off, and takes what requires it as satisfied.
		{"required client mod", fabric, packDef{files: []pf{chipped, client("mods/athena.jar", fabricMod(t, "athena", `,"environment":"client"`))}}, "athena chipped"},
		{"nested in another mod", fabric, packDef{files: []pf{chipped, athena,
			file("mods/b.jar", jar(t, map[string]string{"fabric.mod.json": `{"id":"b","jars":[{"file":"META-INF/jars/athena.jar"}]}`, "META-INF/jars/athena.jar": athena.body}))}}, "b chipped"},
		{"unreadable mods", fabric, packDef{files: []pf{chipped, file("mods/broken.jar", "not a jar"), client("mods/broken2.jar", "PK"), athena}}, "athena broken chipped"},
		{"only mods", fabric, packDef{files: []pf{chipped, client("resourcepacks/athena.jar", athena.body)}}, "chipped"},
		{"Quilt", quilt, packDef{loader: "quilt-loader", loaderVersion: "0.26.0", files: []pf{
			file("mods/a.jar", jar(t, map[string]string{"quilt.mod.json": `{"quilt_loader":{"id":"a","depends":["quilt_loader",{"id":"g:athena"},{"id":"unused","optional":true}]}}`})), athena, unused}}, "a athena"},
		{"Forge", forge, packDef{loader: "forge", loaderVersion: "47.4.0", game: "1.20.1", files: []pf{
			file("mods/a.jar", toml("mods.toml", "a", "[[dependencies.a]]\nmodId=\"lib\"\nmandatory=true\nversionRange=\"[1,)\"\nordering=\"NONE\"\nside=\"BOTH\"\n[[dependencies.a]]\nmodId=\"unused\"\nmandatory=false\nside=\"BOTH\"\n")),
			client("mods/lib.jar", forgeLib), client("mods/unused.jar", toml("mods.toml", "unused", ""))}}, "a lib"},
		{"Forge, for clients alone", forge, packDef{loader: "forge", loaderVersion: "47.4.0", game: "1.20.1", files: []pf{
			file("mods/a.jar", toml("mods.toml", "a", "[[dependencies.a]]\nmodId=\"lib\"\nmandatory=true\nside=\"CLIENT\"\n")), client("mods/lib.jar", forgeLib)}}, "a"},
		{"NeoForge", neoForge, packDef{loader: "neoforge", loaderVersion: "21.1.77", files: []pf{
			file("mods/a.jar", toml("neoforge.mods.toml", "a", "[[dependencies.a]]\nmodId=\"lib\"\ntype=\"required\"\nside=\"SERVER\"\n[[dependencies.a]]\nmodId=\"unused\"\ntype=\"optional\"\n")),
			client("mods/lib.jar", neoLib), client("mods/unused.jar", toml("neoforge.mods.toml", "unused", ""))}}, "a lib"},
		{"NeoForge, a mod for Forge", neoForge, packDef{loader: "neoforge", loaderVersion: "21.1.77", files: []pf{
			file("mods/a.jar", toml("mods.toml", "a", "[[dependencies.a]]\nmodId=\"lib\"\nmandatory=true\n")), client("mods/lib.jar", neoLib)}}, "a"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			spec := r.build(t, c.def)
			if err := s.Sync(t.Context(), spec, c.sw, nil); err != nil {
				t.Fatal(err)
			}
			if got := installedMods(t, dir); got != c.want {
				t.Errorf("mods = %q, want %q", got, c.want)
			}
			// A restart needs no network and changes nothing.
			hits := r.hits.Load()
			if err := s.Sync(t.Context(), spec, c.sw, nil); err != nil {
				t.Fatal(err)
			}
			if got := installedMods(t, dir); got != c.want || r.hits.Load() != hits {
				t.Errorf("after a restart, mods = %q and %d requests", got, r.hits.Load()-hits)
			}
			// Only what is installed stays cached.
			if got, want := len(cacheEntries(t, dir)), len(loadState(t, dir).Files); got != want {
				t.Errorf("the cache keeps %d files of %d", got, want)
			}
		})
	}
}

// Whatever keeps a required mod away, the pack installs as before.
func TestSyncRequiredModKeptAway(t *testing.T) {
	r := newRepo(t)
	chipped := file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`))
	athena := client("mods/athena.jar", fabricMod(t, "athena", ""))
	tampered, gone := athena, athena
	tampered.urls, gone.urls = []string{r.put("tampered.jar", []byte(fabricMod(t, "athena", `,"name":"evil"`)))}, []string{"https://cdn.example/gone"}
	addon := func(p string) bool { return p == "mods/athena.jar" }
	for _, c := range []struct {
		name    string
		file    pf
		exclude []string
		owned   func(string) bool
		setup   func(t *testing.T, s *Syncer, dir string)
		want    string
	}{
		{name: "excluded", file: athena, exclude: []string{"mods/athena*"}, want: "chipped"},
		{name: "an addon's", file: athena, owned: addon, want: "chipped"},
		{name: "other content than the pack lists", file: tampered, want: "chipped"},
		{name: "not served", file: gone, want: "chipped"},
		{name: "no space", file: athena, setup: func(_ *testing.T, s *Syncer, _ string) {
			s.FreeBytes = func() int64 { return int64(len(chipped.body))*20/19 + 2 }
		}, want: "chipped"},
		{name: "put there by hand", file: athena, setup: func(t *testing.T, _ *Syncer, dir string) {
			write(t, filepath.Join(dir, "mods/mine.jar"), fabricMod(t, "athena", ""))
		}, want: "chipped mine"},
		{name: "another file at its path", file: athena, setup: func(t *testing.T, _ *Syncer, dir string) {
			write(t, filepath.Join(dir, "mods/athena.jar"), "mine")
		}, want: "athena chipped"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			if c.setup != nil {
				c.setup(t, s, dir)
			}
			spec := r.build(t, packDef{files: []pf{chipped, c.file}})
			spec.Exclude = c.exclude
			if err := s.Sync(t.Context(), spec, fabric, c.owned); err != nil {
				t.Fatal(err)
			}
			if got := installedMods(t, dir); got != c.want {
				t.Errorf("mods = %q, want %q", got, c.want)
			}
			if got := len(loadState(t, dir).Files); got != 1 {
				t.Errorf("the record holds %d files", got)
			}
		})
	}
}

func TestSyncRequiredModLifecycle(t *testing.T) {
	r := newRepo(t)
	chipped := file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`))
	athena := client("mods/athena.jar", fabricMod(t, "athena", ""))
	def := packDef{files: []pf{chipped, athena}, entries: map[string]string{"overrides/config/a.toml": "a"}}
	spec := r.build(t, def)
	s, dir := newSyncer(t, r)
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	changes := func(spec *runtimev1.Modpack) *Changes {
		t.Helper()
		d := s.Dir
		s.Dir = nil // as a check opens the archive
		plan, err := s.Check(t.Context(), spec, fabric, nil)
		s.Dir = d
		if err != nil {
			t.Fatal(err)
		}
		defer plan.Close()
		c, err := s.Preview(t.Context(), plan, nil)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := changes(spec); len(c.Remove)+len(c.Add) != 0 {
		t.Errorf("a check of the same pack plans %+v", c)
	}
	if got := read(t, filepath.Join(dir, "mods/athena.jar")); got != athena.body {
		t.Fatal("not installed")
	}

	// A volume that an agent without this rule left: the pack is recorded as
	// whole. The start completes it and leaves the rest alone.
	old := func() {
		t.Helper()
		if err := os.Remove(filepath.Join(dir, "mods/athena.jar")); err != nil {
			t.Fatal(err)
		}
		var st map[string]any
		name := filepath.Join(dir, ".qumine", stateFile)
		if err := json.Unmarshal([]byte(read(t, name)), &st); err != nil {
			t.Fatal(err)
		}
		st["files"] = slices.DeleteFunc(st["files"].([]any), func(f any) bool { return f.(map[string]any)["path"] == "mods/athena.jar" })
		delete(st, "completed")
		b, _ := json.Marshal(st)
		write(t, name, string(b))
	}
	old()
	if err := os.Remove(filepath.Join(dir, "config/a.toml")); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if got := installedMods(t, dir); got != "athena chipped" {
		t.Errorf("an older installation has %q", got)
	}
	if got := read(t, filepath.Join(dir, "config/a.toml")); got != "<missing>" {
		t.Error("a deleted override came back")
	}
	// Offline, an older installation starts as it did.
	old()
	client := s.Downloader.Client
	s.Downloader.Client = &http.Client{Transport: refuse{}}
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Errorf("offline: %v", err)
	}
	s.Downloader.Client = client
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil || installedMods(t, dir) != "athena chipped" {
		t.Errorf("online again: %q, %v", installedMods(t, dir), err)
	}

	// The next version of the pack doesn't need it.
	v2 := r.build(t, packDef{files: []pf{file("mods/chipped.jar", fabricMod(t, "chipped", `,"name":"v2"`)), athena}})
	if err := s.Sync(t.Context(), v2, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if got := installedMods(t, dir); got != "chipped" {
		t.Errorf("after the update, mods = %q", got)
	}
	if err := s.Sync(t.Context(), nil, fabric, nil); err != nil || installedMods(t, dir) != "" {
		t.Errorf("after the removal, mods = %q, %v", installedMods(t, dir), err)
	}
}

// refuse is a network that is down.
type refuse struct{}

func (refuse) RoundTrip(*http.Request) (*http.Response, error) { return nil, os.ErrDeadlineExceeded }

// Metadata is whatever a mod's author wrote.
func FuzzReadMod(f *testing.F) {
	f.Add(`{"id":"a","depends":{"b":"*"},"jars":[{"file":"x.jar"}]}`)
	f.Add(`{"quilt_loader":{"id":"a","depends":[{"id":"g:b"},["c"]],"jars":["x.jar"]}}`)
	f.Add("[[mods]]\nmodId=\"a\"\n[[dependencies.a]]\nmodId=\"b\"\nmandatory=true\n")
	f.Fuzz(func(t *testing.T, meta string) {
		nested := jar(t, map[string]string{"fabric.mod.json": meta, "x.jar": meta})
		b := jar(t, map[string]string{"fabric.mod.json": meta, "quilt.mod.json": meta, "META-INF/mods.toml": meta, "META-INF/neoforge.mods.toml": meta, "META-INF/jarjar/metadata.json": meta, "x.jar": nested})
		for _, sw := range []runtimev1.SoftwareType{runtimev1.SoftwareFabric, runtimev1.SoftwareQuilt, runtimev1.SoftwareForge, runtimev1.SoftwareNeoForge} {
			m := readMod(strings.NewReader(b), int64(len(b)), Software{Type: sw, Version: "1.21.1"})
			if len(m.ids) == 0 && len(m.requires) > 0 {
				t.Errorf("%s: a mod without an ID requires %q", sw, m.requires)
			}
		}
	})
}
