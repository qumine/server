package modpack

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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

	"github.com/qumine/server/modpack/mrpack"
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
func TestLibraries(t *testing.T) {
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

func loadLibraries(t *testing.T, dir string) libraries {
	t.Helper()
	var libs libraries
	if err := json.Unmarshal([]byte(read(t, filepath.Join(dir, ".qumine", librariesFile))), &libs); err != nil {
		t.Fatal(err)
	}
	return libs
}

// A syncing is a server that starts again and again on one volume.
type syncing struct {
	t   *testing.T
	s   *Syncer
	dir string
	r   *repo
}

func (y *syncing) start(spec *runtimev1.Modpack, want string) {
	y.t.Helper()
	if err := y.s.Sync(y.t.Context(), spec, fabric, nil); err != nil {
		y.t.Fatal(err)
	}
	if got := installedMods(y.t, y.dir); got != want {
		y.t.Errorf("mods = %q, want %q", got, want)
	}
}

func (y *syncing) offline(fn func()) {
	online := y.s.Downloader.Client
	y.s.Downloader.Client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return nil, os.ErrDeadlineExceeded })}
	fn()
	y.s.Downloader.Client = online
}

func (y *syncing) remove(name string) {
	y.t.Helper()
	if err := os.RemoveAll(filepath.Join(y.dir, name)); err != nil {
		y.t.Fatal(err)
	}
}

func newSyncing(t *testing.T) *syncing {
	r := newRepo(t)
	s, dir := newSyncer(t, r)
	return &syncing{t, s, dir, r}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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

// Whatever keeps a library away, the pack installs as before, and the next
// start looks again if that can help.
func TestLibraryKeptAway(t *testing.T) {
	r := newRepo(t)
	chipped := file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`))
	athena := client("mods/athena.jar", fabricMod(t, "athena", ""))
	tampered, gone, elsewhere := athena, athena, athena
	tampered.urls, gone.urls = []string{r.put("tampered.jar", []byte(fabricMod(t, "athena", `,"name":"evil"`)))}, []string{"https://cdn.example/later.jar"}
	// Hosting refuses packs whose server files are on other hosts. It doesn't
	// see this one.
	elsewhere.urls = []string{"https://evil.example/athena.jar"}
	for _, c := range []struct {
		name    string
		file    pf
		exclude []string
		setup   func(t *testing.T, s *Syncer, dir string)
		want    string
		// again has the next start look again, and later what it finds after
		// what keeps the mod away is over.
		again bool
		later func(s *Syncer)
	}{
		{name: "excluded", file: athena, exclude: []string{"mods/athena*"}, want: "chipped"},
		{name: "other content than the pack lists", file: tampered, want: "chipped", again: true},
		{name: "on another host", file: elsewhere, want: "chipped", again: true},
		{name: "not served for now", file: gone, want: "chipped", again: true, later: func(*Syncer) { r.put("later.jar", []byte(athena.body)) }},
		{name: "no space for now", file: athena, setup: func(_ *testing.T, s *Syncer, dir string) {
			s.FreeBytes = func() int64 {
				if _, err := os.Stat(filepath.Join(dir, "mods/chipped.jar")); err == nil {
					return 10
				}
				return 1 << 20
			}
		}, want: "chipped", again: true, later: func(s *Syncer) { s.FreeBytes = nil }},
		{name: "put there by hand", file: athena, setup: func(t *testing.T, _ *Syncer, dir string) {
			write(t, filepath.Join(dir, "mods/mine.jar"), fabricMod(t, "athena", ""))
		}, want: "chipped mine"},
		{name: "another file at its path", file: athena, setup: func(t *testing.T, _ *Syncer, dir string) {
			write(t, filepath.Join(dir, "mods/athena.jar"), "mine")
		}, want: "athena chipped"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, dir := newSyncer(t, r)
			y := &syncing{t, s, dir, r}
			asked := hostsAsked(s)
			if c.setup != nil {
				c.setup(t, s, dir)
			}
			spec := r.build(t, packDef{files: []pf{chipped, c.file}})
			spec.Exclude = c.exclude
			for range 3 {
				y.start(spec, c.want)
				if libs := loadLibraries(t, dir); len(libs.Added) != 0 || libs.Done == c.again {
					t.Errorf("journal = %+v", libs)
				}
			}
			if c.later != nil {
				c.later(s)
				y.start(spec, "athena chipped")
			}
			if got := asked(); !slices.Equal(got, []string{"cdn.example"}) {
				t.Errorf("asked %q", got)
			}
		})
	}
}

func TestLibrariesInTime(t *testing.T) {
	y := newSyncing(t)
	slow := client("mods/slow.jar", fabricMod(t, "slow", ""))
	slow.urls = []string{y.r.put("slow.jar", []byte(slow.body))}
	spec := y.r.build(t, packDef{files: []pf{file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`)),
		client("mods/athena.jar", fabricMod(t, "athena", "")), slow}})
	next, stuck := y.s.Downloader.Client.Transport, true
	y.s.Downloader.Client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if stuck && strings.HasSuffix(req.URL.Path, "/slow.jar") {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return next.RoundTrip(req)
	})}
	y.s.LibrariesBudget = 500 * time.Millisecond
	y.start(spec, "chipped")
	if libs := loadLibraries(t, y.dir); libs.Done || len(libs.Added) != 0 {
		t.Errorf("out of time, journal = %+v", libs)
	}
	stuck, y.s.LibrariesBudget = false, 0
	y.start(spec, "athena chipped")
}

// A server that was ready keeps what it runs with, whatever is unfinished,
// until its owner chooses something else.
func TestLibrariesOfARunningServer(t *testing.T) {
	y := newSyncing(t)
	athena := client("mods/athena.jar", fabricMod(t, "athena", ""))
	athena.urls = []string{"https://cdn.example/later.jar"}
	needs := fabricMod(t, "chipped", `,"depends":{"athena":"*"}`)
	spec := y.r.build(t, packDef{files: []pf{file("mods/chipped.jar", needs), athena}})
	y.start(spec, "chipped")
	if err := LibrariesWork(y.s.Dir); err != nil {
		t.Fatal(err)
	}
	y.r.put("later.jar", []byte(athena.body))
	hits := y.r.hits.Load()
	y.start(spec, "chipped")
	if y.r.hits.Load() != hits {
		t.Errorf("%d requests for a server that runs", y.r.hits.Load()-hits)
	}
	// Nor is one brought back that its owner deleted, or anything else changed.
	y.start(y.r.build(t, packDef{files: []pf{file("mods/chipped.jar", needs+" "), athena}}), "athena chipped")
	if err := LibrariesWork(y.s.Dir); err != nil {
		t.Fatal(err)
	}
	y.remove("mods/athena.jar")
	write(t, filepath.Join(y.dir, "mods/mine.jar"), fabricMod(t, "mine", `,"depends":{"athena":"*"}`))
	y.start(y.r.build(t, packDef{files: []pf{file("mods/chipped.jar", needs+" "), athena}}), "chipped mine")
	y.remove("mods/mine.jar")
	// It also ran if nothing could be recorded before that.
	next := y.r.build(t, packDef{files: []pf{file("mods/chipped.jar", needs+"  "), athena}})
	plan, err := y.s.Check(t.Context(), next, fabric, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	if err := errors.Join(y.s.Apply(t.Context(), plan), LibrariesWork(y.s.Dir)); err != nil {
		t.Fatal(err)
	}
	y.start(next, "chipped")
	// An update is another choice.
	y.start(spec, "athena chipped")
}

// A library that its owner replaced isn't fetched before the server may start.
func TestLibraryReplaced(t *testing.T) {
	y := newSyncing(t)
	spec := y.r.build(t, packDef{files: []pf{file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`)), client("mods/athena.jar", fabricMod(t, "athena", ""))}})
	y.start(spec, "athena chipped")
	y.remove("mods/athena.jar")
	y.remove(cacheDir)
	write(t, filepath.Join(y.dir, "mods/mine.jar"), fabricMod(t, "athena", ""))
	y.offline(func() { y.start(spec, "chipped mine") })
	y.start(spec, "chipped mine")
	// The next choice counts it as there.
	next := y.r.build(t, packDef{files: []pf{file("mods/chipped.jar", fabricMod(t, "chipped", `,"name":"v2","depends":{"athena":"*"}`)), client("mods/athena.jar", fabricMod(t, "athena", ""))}})
	y.start(next, "chipped mine")
	if libs := loadLibraries(t, y.dir); len(libs.Added) != 0 || !libs.Done {
		t.Errorf("journal = %+v", libs)
	}
}

// Every file of ours is in the journal before it is placed.
func TestLibrariesInterrupted(t *testing.T) {
	y := newSyncing(t)
	a, b := client("mods/a.jar", fabricMod(t, "a", "")), client("mods/b.jar", fabricMod(t, "b", ""))
	spec := y.r.build(t, packDef{files: []pf{file("mods/needs.jar", fabricMod(t, "needs", `,"depends":{"a":"*","b":"*"}`)), a, b}})
	y.start(spec, "a b needs")
	y.remove("mods/a.jar")
	y.remove("mods/b.jar")
	// The volume fails at the second.
	libs := &libraries{For: loadLibraries(t, y.dir).For}
	var needed []candidate
	for _, f := range []pf{a, b} {
		sum := sha512hex([]byte(f.body))
		needed = append(needed, candidate{f: mrpack.File{Path: f.path, SHA512: sum}})
	}
	write(t, filepath.Join(y.dir, y.s.cachePath(sha512Sum(needed[0].f.SHA512))), a.body)
	if err := y.s.commitLibraries(libs, needed, true); err == nil {
		t.Fatal("the commit didn't fail")
	}
	if got := loadLibraries(t, y.dir); installedMods(t, y.dir) != "a needs" || len(got.Added) != 2 || got.Done {
		t.Fatalf("mods = %q, journal = %+v", installedMods(t, y.dir), got)
	}
	y.start(spec, "a b needs")
	// Both are still ours: they go with what required them.
	y.start(y.r.build(t, packDef{files: []pf{file("mods/needs.jar", fabricMod(t, "needs", "")), a, b}}), "needs")
}

// What counts are the files that the server runs.
func TestLibrariesOfTheRealFiles(t *testing.T) {
	y := newSyncing(t)
	needs := func(id, dep string) string { return fabricMod(t, id, `,"depends":{"`+dep+`":"*"}`) }
	athena, other := client("mods/athena.jar", fabricMod(t, "athena", "")), client("mods/other.jar", fabricMod(t, "other", ""))
	pack := func(name, override string) *runtimev1.Modpack {
		return y.r.build(t, packDef{files: []pf{file("mods/"+name+".jar", fabricMod(t, name, "")), athena, other}, entries: map[string]string{"overrides/mods/mine.jar": override}})
	}
	y.start(pack("v1", needs("mine", "athena")), "athena mine v1")
	// The owner's own version of an override stays, and what the new one would
	// require isn't installed.
	write(t, filepath.Join(y.dir, "mods/mine.jar"), fabricMod(t, "mine", ""))
	y.start(pack("v2", needs("mine", "other")), "mine v2")
}

func TestLibrariesOfOtherPacks(t *testing.T) {
	y := newSyncing(t)
	chipped := file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`))
	athena := client("mods/athena.jar", fabricMod(t, "athena", ""))
	spec := y.r.build(t, packDef{files: []pf{chipped, athena}, entries: map[string]string{"overrides/config/a.toml": "a"}})
	y.start(spec, "athena chipped")
	// The check of an upgrade plans nothing for it.
	d := y.s.Dir
	y.s.Dir = nil
	plan, err := y.s.Check(t.Context(), spec, fabric, nil)
	y.s.Dir = d
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	if c, err := y.s.Preview(t.Context(), plan, nil); err != nil || len(c.Remove)+len(c.Add) != 0 {
		t.Errorf("a check of the same pack plans %+v, %v", c, err)
	}
	// It is undone with an exclude.
	without := *spec
	without.Exclude = []string{"mods/athena.jar"}
	y.start(&without, "chipped")
	y.start(spec, "athena chipped")
	// The next version has other content at its path, for servers now.
	y.start(y.r.build(t, packDef{files: []pf{chipped, file("mods/athena.jar", fabricMod(t, "athena", `,"name":"v2"`))}}), "athena chipped")
	if libs := loadLibraries(t, y.dir); len(libs.Added) != 0 || len(loadState(t, y.dir).Files) != 2 {
		t.Errorf("journal = %+v", libs)
	}
	y.start(spec, "athena chipped")
	// So has another, with the same content among its overrides.
	override := y.r.build(t, packDef{files: []pf{chipped}, entries: map[string]string{"overrides/mods/athena.jar": athena.body}})
	y.start(override, "athena chipped")
	y.start(override, "athena chipped")
	y.start(spec, "athena chipped")
	// Another one doesn't list it, and one doesn't need it.
	y.start(y.r.build(t, packDef{files: []pf{chipped}}), "chipped")
	y.start(spec, "athena chipped")
	y.start(y.r.build(t, packDef{files: []pf{file("mods/chipped.jar", fabricMod(t, "chipped", "")), athena}}), "chipped")
	y.start(spec, "athena chipped")
	y.start(nil, "")
}

// An older agent runs the volume for a while and takes the library for a file
// of the pack. The record is never a reason not to start.
func TestLibrariesJournal(t *testing.T) {
	y := newSyncing(t)
	needs, athena := file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`)), client("mods/athena.jar", fabricMod(t, "athena", ""))
	y.start(y.r.build(t, packDef{files: []pf{needs, athena}}), "athena chipped")
	journal := read(t, filepath.Join(y.dir, ".qumine", librariesFile))
	own := y.r.build(t, packDef{files: []pf{file("mods/athena.jar", athena.body), client("mods/other.jar", fabricMod(t, "other", ""))}})
	y.start(own, "athena")
	write(t, filepath.Join(y.dir, ".qumine", librariesFile), journal)
	y.start(own, "athena")
	write(t, filepath.Join(y.dir, ".qumine", librariesFile), "{")
	y.start(own, "athena")
	y.start(nil, "")
	// A removal that was cut short is finished.
	y.start(y.r.build(t, packDef{files: []pf{needs, athena}}), "athena chipped")
	y.remove("mods/chipped.jar")
	y.remove(".qumine/" + stateFile)
	y.start(nil, "")
}

// A volume that an agent up to v0.9.2 left: the pack is recorded as whole.
func TestLibrariesOfAnOlderInstallation(t *testing.T) {
	y := newSyncing(t)
	spec := y.r.build(t, packDef{files: []pf{file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`)), client("mods/athena.jar", fabricMod(t, "athena", ""))},
		entries: map[string]string{"overrides/config/a.toml": "a"}})
	y.start(spec, "athena chipped")
	old := func(world bool) {
		t.Helper()
		y.remove("world")
		y.remove("mods/athena.jar")
		y.remove(".qumine/" + librariesFile)
		y.remove("config/a.toml")
		if world {
			// The older agent may have repaired a file since, so the times say
			// nothing.
			write(t, filepath.Join(y.dir, "world/level.dat"), "saved")
			at := time.Now().Add(-time.Hour)
			if err := os.Chtimes(filepath.Join(y.dir, "world/level.dat"), at, at); err != nil {
				t.Fatal(err)
			}
		}
		y.s.AdoptLibraries(nil)
	}
	// With a world, it counts as one that ran: nothing is changed or even asked
	// for, whatever the metadata says.
	old(true)
	hits := y.r.hits.Load()
	y.start(spec, "chipped")
	y.start(spec, "chipped")
	if y.r.hits.Load() != hits {
		t.Errorf("%d requests for a server that runs", y.r.hits.Load()-hits)
	}
	// A record that can't be read says as little as none.
	write(t, filepath.Join(y.dir, ".qumine", librariesFile), "{")
	y.s.AdoptLibraries(nil)
	y.start(spec, "chipped")
	if y.r.hits.Load() != hits {
		t.Errorf("%d requests for a server that runs, with a broken record", y.r.hits.Load()-hits)
	}
	// Without one, nobody ever could join. The start completes the pack and
	// leaves the rest alone. Offline it starts as it did.
	old(false)
	y.offline(func() { y.start(spec, "chipped") })
	y.start(spec, "athena chipped")
	if got := read(t, filepath.Join(y.dir, "config/a.toml")); got != "<missing>" {
		t.Error("a deleted override came back")
	}
}

// A pack that this agent installs is decided about, also if the start fails
// before that and the server has a world already.
func TestLibrariesOfAFailedStart(t *testing.T) {
	y := newSyncing(t)
	write(t, filepath.Join(y.dir, "world/level.dat"), "saved")
	spec := y.r.build(t, packDef{files: []pf{file("mods/chipped.jar", fabricMod(t, "chipped", `,"depends":{"athena":"*"}`)), client("mods/athena.jar", fabricMod(t, "athena", ""))}})
	failed := func() {
		t.Helper()
		plan, err := y.s.Check(t.Context(), spec, fabric, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer plan.Close()
		if err := y.s.Apply(t.Context(), plan); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		failed()
		y.s.AdoptLibraries(nil)
		y.start(spec, "athena chipped")
		// Once more, after a removal of the pack from a server that ran.
		if err := LibrariesWork(y.s.Dir); err != nil {
			t.Fatal(err)
		}
		y.start(nil, "")
		if err := LibrariesWork(y.s.Dir); err != nil {
			t.Fatal(err)
		}
	}
}

// A library becomes a file of the pack. Wherever that is interrupted, by an
// error or for good, the retry goes on, and so does the way back.
func TestLibraryTakenOverByThePack(t *testing.T) {
	needs := fabricMod(t, "needs", `,"depends":{"athena":"*"}`)
	for _, back := range []bool{false, true} {
		for _, hard := range []bool{false, true} {
			for at := 1; at <= 3; at++ {
				t.Run(fmt.Sprintf("back %v, hard %v, at file %d", back, hard, at), func(t *testing.T) {
					y := newSyncing(t)
					v1 := y.r.build(t, packDef{files: []pf{file("mods/needs.jar", needs), client("mods/athena.jar", fabricMod(t, "athena", ""))}})
					y.start(v1, "athena needs")
					if err := LibrariesWork(y.s.Dir); err != nil {
						t.Fatal(err)
					}
					v2 := y.r.build(t, packDef{files: []pf{file("mods/a.jar", fabricMod(t, "a", "")), file("mods/athena.jar", fabricMod(t, "athena", `,"name":"v2"`)), file("mods/z.jar", fabricMod(t, "z", "")), file("mods/needs.jar", needs)}})
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					y.s.Log = slog.New(&interrupter{Handler: slog.DiscardHandler, at: at, stop: func() {
						if cancel(); hard {
							panic("killed")
						}
					}})
					func() {
						defer func() { _ = recover() }()
						if err := y.s.Sync(ctx, v2, fabric, nil); err == nil {
							t.Fatal("not interrupted")
						}
					}()
					y.s.Log = nil
					switch {
					case back && hard:
						// Of a file placed right before the agent was killed, no
						// record tells, whoever brought it.
						if err := y.s.Sync(t.Context(), v1, fabric, nil); err != nil || !strings.Contains(installedMods(t, y.dir), "athena") {
							t.Errorf("mods = %q, %v", installedMods(t, y.dir), err)
						}
						return
					case back:
						y.start(v1, "athena needs")
					default:
						y.start(v2, "a athena needs z")
					}
					// Whoever has it now, it goes with the pack.
					y.start(nil, "")
				})
			}
		}
	}
}

// An interrupter stops at the file that the agent has installed as the at-th.
type interrupter struct {
	slog.Handler
	at   int
	stop func()
}

func (i *interrupter) Enabled(context.Context, slog.Level) bool { return true }

func (i *interrupter) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "installed modpack file" {
		if i.at--; i.at == 0 {
			i.stop()
		}
	}
	return nil
}

// What keeps a server from starting is named by the installed mods, also by
// those nested in others.
func TestReadInstalledMods(t *testing.T) {
	y := newSyncing(t)
	inner := fabricMod(t, "inner", `,"depends":{"athena":"*"}`)
	write(t, filepath.Join(y.dir, "mods/outer.jar"), jar(t, map[string]string{"inner.jar": inner, "natives/lwjgl-tinyexr.jar": "",
		"fabric.mod.json": `{"id":"outer","depends":{"inner":"*","minecraft":"*"},"jars":[{"file":"inner.jar"}]}`}))
	write(t, filepath.Join(y.dir, "mods/broken.jar"), "no mod")
	got := ReadInstalledMods(t.Context(), y.s.Dir, Software{Type: runtimev1.SoftwareFabric, Version: "1.21.1"})
	if !got.IDs["outer"] || !got.IDs["inner"] || got.IDs["minecraft"] || !maps.Equal(got.Missing, map[string]string{"athena": "inner"}) || !slices.Equal(got.LWJGL, []string{"outer"}) {
		t.Errorf("installed = %+v", got)
	}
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
			m := readMod(strings.NewReader(b), int64(len(b)), Software{Type: sw, Version: "1.21.1"}, &nestedLimit{ctx: t.Context(), jars: 100, bytes: 1 << 20})
			if len(m.ids) == 0 && len(m.requires) > 0 {
				t.Errorf("%s: a mod without an ID requires %q", sw, m.requires)
			}
		}
	})
}
