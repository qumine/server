package modpack

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
		{"required by a nested mod that is required", fabric, packDef{files: []pf{athena,
			file("mods/a.jar", jar(t, map[string]string{"fabric.mod.json": `{"id":"a","depends":{"inner":"*"},"jars":[{"file":"i.jar"}]}`, "i.jar": fabricMod(t, "inner", `,"depends":{"athena":"*"}`)}))}}, "a athena"},
		{"required by a nested mod that nothing requires", fabric, packDef{files: []pf{athena,
			file("mods/a.jar", jar(t, map[string]string{"fabric.mod.json": `{"id":"a","jars":[{"file":"i.jar"}]}`, "i.jar": fabricMod(t, "inner", `,"depends":{"athena":"*"}`)}))}}, "a"},
		{"required by a nested mod on Forge", forge, packDef{loader: "forge", loaderVersion: "47.4.0", game: "1.20.1", files: []pf{client("mods/lib.jar", forgeLib),
			file("mods/a.jar", jar(t, map[string]string{"META-INF/jarjar/metadata.json": `{"jars":[{"path":"META-INF/jarjar/i.jar"}]}`,
				"META-INF/jarjar/i.jar": toml("mods.toml", "inner", "[[dependencies.inner]]\nmodId=\"lib\"\nmandatory=true\n")}))}}, "a lib"},
		// The pack tells the loader otherwise. Better MC and Prominence II do.
		{"not required after all, on Fabric", fabric, packDef{files: []pf{chipped, athena},
			entries: map[string]string{"overrides/config/fabric_loader_dependencies.json": `{"version":1,"overrides":{"chipped":{"-depends":{"athena":"IGNORED"}}}}`}}, "chipped"},
		{"not required after all, on NeoForge", neoForge, packDef{loader: "neoforge", loaderVersion: "21.1.77", files: []pf{client("mods/lib.jar", neoLib),
			file("mods/a.jar", toml("neoforge.mods.toml", "a", "[[dependencies.a]]\nmodId=\"lib\"\n"))},
			entries: map[string]string{"overrides/config/fml.toml": "dependencyOverrides = {a = [\"-lib\"]}\n"}}, "a"},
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

// Whatever keeps a required mod away, the pack installs as before, and the
// next start looks again if that can help.
func TestSyncRequiredModKeptAway(t *testing.T) {
	r := newRepo(t)
	chipped := file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`))
	athena := client("mods/athena.jar", fabricMod(t, "athena", ""))
	tampered, gone, elsewhere := athena, athena, athena
	tampered.urls, gone.urls = []string{r.put("tampered.jar", []byte(fabricMod(t, "athena", `,"name":"evil"`)))}, []string{"https://cdn.example/later.jar"}
	// Hosting refuses packs whose server files are on other hosts. It doesn't
	// see this one.
	elsewhere.urls = []string{"https://evil.example/athena.jar"}
	addon := func(p string) bool { return p == "mods/athena.jar" }
	noSpace := func(_ *testing.T, s *Syncer, dir string) {
		s.FreeBytes = func() int64 {
			if _, err := os.Stat(filepath.Join(dir, "mods/chipped.jar")); err == nil {
				return 10
			}
			return 1 << 20
		}
	}
	for _, c := range []struct {
		name    string
		file    pf
		exclude []string
		owned   func(string) bool
		setup   func(t *testing.T, s *Syncer, dir string)
		want    string
		// again has the next start look again, and later what it finds after
		// what keeps the mod away is over.
		again bool
		later func(s *Syncer)
	}{
		{name: "excluded", file: athena, exclude: []string{"mods/athena*"}, want: "chipped"},
		{name: "an addon's", file: athena, owned: addon, want: "chipped"},
		{name: "other content than the pack lists", file: tampered, want: "chipped", again: true},
		{name: "on another host", file: elsewhere, want: "chipped", again: true},
		{name: "not served for now", file: gone, want: "chipped", again: true, later: func(*Syncer) { r.put("later.jar", []byte(athena.body)) }},
		{name: "no space for now", file: athena, setup: noSpace, want: "chipped", again: true, later: func(s *Syncer) { s.FreeBytes = nil }},
		{name: "put there by hand", file: athena, setup: func(t *testing.T, _ *Syncer, dir string) {
			write(t, filepath.Join(dir, "mods/mine.jar"), fabricMod(t, "athena", ""))
		}, want: "chipped mine"},
		{name: "another file at its path", file: athena, setup: func(t *testing.T, _ *Syncer, dir string) {
			write(t, filepath.Join(dir, "mods/athena.jar"), "mine")
		}, want: "athena chipped"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			asked := hostsAsked(s)
			if c.setup != nil {
				c.setup(t, s, dir)
			}
			spec := r.build(t, packDef{files: []pf{chipped, c.file}})
			spec.Exclude = c.exclude
			sync := func() {
				t.Helper()
				if err := s.Sync(t.Context(), spec, fabric, c.owned); err != nil {
					t.Fatal(err)
				}
			}
			sync()
			if got := installedMods(t, dir); got != c.want {
				t.Errorf("mods = %q, want %q", got, c.want)
			}
			if st := loadState(t, dir); len(st.Files) != 1 || (st.Required.Mods == "") != c.again {
				t.Errorf("recorded %d files, look again: %v", len(st.Files), st.Required.Mods == "")
			}
			if c.later != nil {
				c.later(s)
				sync()
				if got := installedMods(t, dir); got != "athena chipped" {
					t.Errorf("later, mods = %q", got)
				}
			}
			if got := asked(); !slices.Equal(got, []string{"cdn.example"}) {
				t.Errorf("asked %q", got)
			}
		})
	}
}

// hostsAsked returns the hosts that s downloads from.
func hostsAsked(s *Syncer) func() []string {
	next := s.Downloader.Client.Transport
	var mu sync.Mutex
	var hosts []string
	s.Downloader.Client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		if !slices.Contains(hosts, req.URL.Host) {
			hosts = append(hosts, req.URL.Host)
		}
		mu.Unlock()
		return next.RoundTrip(req)
	})}
	return func() []string { return hosts }
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSyncRequiredModsInTime(t *testing.T) {
	r := newRepo(t)
	chipped := file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`))
	slow := client("mods/slow.jar", fabricMod(t, "slow", ""))
	slow.urls = []string{r.put("slow.jar", []byte(slow.body))}
	spec := r.build(t, packDef{files: []pf{chipped, client("mods/athena.jar", fabricMod(t, "athena", "")), slow}})
	s, dir := newSyncer(t, r)
	next, stuck := s.Downloader.Client.Transport, true
	s.Downloader.Client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if stuck && strings.HasSuffix(req.URL.Path, "/slow.jar") {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return next.RoundTrip(req)
	})}
	s.RequiredBudget = 500 * time.Millisecond
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
		t.Fatal(err)
	}
	if st := loadState(t, dir); installedMods(t, dir) != "chipped" || st.Pack == "" || st.Required.Mods != "" {
		t.Errorf("out of time, mods = %q, record %+v", installedMods(t, dir), st.Required)
	}
	stuck, s.RequiredBudget = false, 0
	if err := s.Sync(t.Context(), spec, fabric, nil); err != nil || installedMods(t, dir) != "athena chipped" {
		t.Errorf("the next start has %q, %v", installedMods(t, dir), err)
	}
	// Whoever stops the start stops the search.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Sync(ctx, spec, fabric, nil); !errors.Is(err, context.Canceled) && err != nil {
		t.Errorf("cancelled: %v", err)
	}
}

// What counts are the files that the server runs.
func TestSyncRequiredModsOfTheRealFiles(t *testing.T) {
	r := newRepo(t)
	needs := func(id, dep string) string { return fabricMod(t, id, `,"depends":{"`+dep+`":"*"}`) }
	athena, other := client("mods/athena.jar", fabricMod(t, "athena", "")), client("mods/other.jar", fabricMod(t, "other", ""))
	pack := func(name, override string) *runtimev1.Modpack {
		return r.build(t, packDef{files: []pf{file("mods/"+name+".jar", fabricMod(t, name, "")), athena, other}, entries: map[string]string{"overrides/mods/mine.jar": override}})
	}
	s, dir := newSyncer(t, r)
	sync := func(spec *runtimev1.Modpack, want string) {
		t.Helper()
		if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
			t.Fatal(err)
		}
		if got := installedMods(t, dir); got != want {
			t.Errorf("mods = %q, want %q", got, want)
		}
	}
	v1 := pack("v1", needs("mine", "athena"))
	sync(v1, "athena mine v1")
	// The customer's own version of an override stays, and what the new one
	// would require isn't installed.
	write(t, filepath.Join(dir, "mods/mine.jar"), fabricMod(t, "mine", ""))
	v2 := pack("v2", needs("mine", "other"))
	sync(v2, "mine v2")
	// A mod added later requires one, brings it along, and goes again.
	write(t, filepath.Join(dir, "mods/addon.jar"), needs("addon", "athena"))
	sync(v2, "addon athena mine v2")
	write(t, filepath.Join(dir, "mods/library.jar"), fabricMod(t, "athena", ""))
	sync(v2, "addon library mine v2")
	if err := os.Remove(filepath.Join(dir, "mods/library.jar")); err != nil {
		t.Fatal(err)
	}
	sync(v2, "addon athena mine v2")
	if err := os.Remove(filepath.Join(dir, "mods/addon.jar")); err != nil {
		t.Fatal(err)
	}
	sync(v2, "mine v2")
}

func TestSyncRequiredModLifecycle(t *testing.T) {
	r := newRepo(t)
	chipped := file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`))
	athena := client("mods/athena.jar", fabricMod(t, "athena", ""))
	spec := r.build(t, packDef{files: []pf{chipped, athena}, entries: map[string]string{"overrides/config/a.toml": "a"}})
	s, dir := newSyncer(t, r)
	sync := func(spec *runtimev1.Modpack, want string) {
		t.Helper()
		if err := s.Sync(t.Context(), spec, fabric, nil); err != nil {
			t.Fatal(err)
		}
		if got := installedMods(t, dir); got != want {
			t.Errorf("mods = %q, want %q", got, want)
		}
	}
	sync(spec, "athena chipped")
	// The check of an upgrade opens the archive.
	d := s.Dir
	s.Dir = nil
	plan, err := s.Check(t.Context(), spec, fabric, nil)
	s.Dir = d
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	if c, err := s.Preview(t.Context(), plan, nil); err != nil || len(c.Remove)+len(c.Add) != 0 {
		t.Errorf("a check of the same pack plans %+v, %v", c, err)
	}

	// A volume that an agent up to v0.9.2 left: the pack is recorded as whole.
	record := filepath.Join(dir, ".qumine", stateFile)
	old := func() {
		t.Helper()
		_ = os.Remove(filepath.Join(dir, "mods/athena.jar"))
		var st map[string]any
		if err := json.Unmarshal([]byte(read(t, record)), &st); err != nil {
			t.Fatal(err)
		}
		st["files"] = slices.DeleteFunc(st["files"].([]any), func(f any) bool { return f.(map[string]any)["path"] == "mods/athena.jar" })
		delete(st, "required")
		b, _ := json.Marshal(st)
		write(t, record, string(b))
	}
	// If the server has saved its world since, it runs: nothing is changed or
	// even asked for, whatever the metadata says.
	old()
	write(t, filepath.Join(dir, "world/level.dat"), "saved")
	saved := func(d time.Duration) {
		t.Helper()
		at := time.Now().Add(d)
		if err := os.Chtimes(filepath.Join(dir, "world/level.dat"), at, at); err != nil {
			t.Fatal(err)
		}
	}
	saved(time.Hour)
	hits := r.hits.Load()
	sync(spec, "chipped")
	sync(spec, "chipped")
	if r.hits.Load() != hits {
		t.Errorf("%d requests for a server that runs", r.hits.Load()-hits)
	}
	// If not, the start completes the pack and leaves the rest alone.
	old()
	saved(-time.Hour)
	if err := os.Remove(filepath.Join(dir, "config/a.toml")); err != nil {
		t.Fatal(err)
	}
	// Offline it starts as it did.
	online := s.Downloader.Client
	s.Downloader.Client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return nil, os.ErrDeadlineExceeded })}
	sync(spec, "chipped")
	s.Downloader.Client = online
	sync(spec, "athena chipped")
	if got := read(t, filepath.Join(dir, "config/a.toml")); got != "<missing>" {
		t.Error("a deleted override came back")
	}

	// It is undone with an exclude.
	without := *spec
	without.Exclude = []string{"mods/athena.jar"}
	sync(&without, "chipped")
	sync(spec, "athena chipped")
	// The next version of the pack doesn't need it.
	sync(r.build(t, packDef{files: []pf{file("mods/chipped.jar", fabricMod(t, "chipped", `,"name":"v2"`)), athena}}), "chipped")
	sync(nil, "")
}

// Metadata is whatever a mod's author wrote.
func FuzzReadMod(f *testing.F) {
	f.Add(`{"id":"a","depends":{"b":"*"},"jars":[{"file":"x.jar"}]}`)
	f.Add(`{"quilt_loader":{"id":"a","depends":[{"id":"g:b"},["c"]],"jars":["x.jar"]}}`)
	f.Add("[[mods]]\nmodId=\"a\"\n[[dependencies.a]]\nmodId=\"b\"\nmandatory=true\n")
	f.Fuzz(func(t *testing.T, meta string) {
		nested := jar(t, map[string]string{"fabric.mod.json": meta, "x.jar": meta})
		b := jar(t, map[string]string{"fabric.mod.json": meta, "quilt.mod.json": meta, "META-INF/mods.toml": meta, "META-INF/neoforge.mods.toml": meta, "META-INF/jarjar/metadata.json": meta, "x.jar": nested})
		for _, sw := range []runtimev1.SoftwareType{runtimev1.SoftwareFabric, runtimev1.SoftwareQuilt, runtimev1.SoftwareForge, runtimev1.SoftwareNeoForge} {
			m := readMod(strings.NewReader(b), int64(len(b)), Software{Type: sw, Version: "1.21.1"}, &nestedLimit{jars: 100, bytes: 1 << 20})
			if len(m.ids) == 0 && len(m.requires) > 0 {
				t.Errorf("%s: a mod without an ID requires %q", sw, m.requires)
			}
		}
	})
}
