package agent

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/dist"

	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/props"
)

// packHost serves packs, their files and addons at https://cdn.example/.
type packHost struct {
	srv      *httptest.Server
	mu       sync.Mutex
	files    map[string][]byte
	requests map[string]int
	// clientOnly are files that packs mark as not for servers.
	clientOnly map[string]bool
}

func newPackHost(t *testing.T) *packHost {
	h := &packHost{files: map[string][]byte{}, requests: map[string]int{}}
	h.srv = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.requests[r.URL.Path]++
		b, ok := h.files[r.URL.Path]
		h.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	return h
}

func sha512Hex(b []byte) string {
	s := sha512.Sum512(b)
	return hex.EncodeToString(s[:])
}

func (h *packHost) put(b []byte) string {
	name := "/f/" + sha512Hex(b)[:16]
	h.mu.Lock()
	h.files[name] = b
	h.mu.Unlock()
	return "https://cdn.example" + name
}

func (h *packHost) addon(name string, b []byte) runtimev1.Addon {
	return runtimev1.Addon{Kind: runtimev1.AddonMod, Name: name, URL: h.put(b), Checksum: "sha512:" + sha512Hex(b)}
}

// pack builds a Fabric 1.21.1 pack of files (index entries) and
// overrides, both by path.
func (h *packHost) pack(t *testing.T, files, overrides map[string][]byte) *runtimev1.Modpack {
	t.Helper()
	entries := []map[string]any{}
	for p, b := range files {
		server := "required"
		if h.clientOnly[p] {
			server = "unsupported"
		}
		entries = append(entries, map[string]any{"path": p, "env": map[string]string{"client": "required", "server": server}, "hashes": map[string]string{"sha512": sha512Hex(b)},
			"downloads": []string{h.put(b)}, "fileSize": len(b)})
	}
	ix, err := json.Marshal(map[string]any{"formatVersion": 1, "game": "minecraft", "versionId": "1", "name": "Pack",
		"files": entries, "dependencies": map[string]string{"minecraft": "1.21.1", "fabric-loader": "0.16.10"}})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("modrinth.index.json")
	_, _ = w.Write(ix)
	for p, b := range overrides {
		w, _ := zw.Create("overrides/" + p)
		_, _ = w.Write(b)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return &runtimev1.Modpack{URL: h.put(buf.Bytes()), Checksum: "sha512:" + sha512Hex(buf.Bytes())}
}

func fabricJar(t *testing.T, id string) []byte {
	t.Helper()
	return fabricMetadata(t, `{"id":"`+id+`"}`)
}

func fabricMetadata(t *testing.T, metadata string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("fabric.mod.json")
	_, _ = w.Write([]byte(metadata))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type moddedServer struct {
	t       *testing.T
	host    *packHost
	dir     string
	d       *datadir.Dir
	configs []runtimev1.ConfigFile
	// bootstrap fills an empty data directory first.
	bootstrap *runtimev1.Bootstrap
}

func newModdedServer(t *testing.T) *moddedServer {
	dir := t.TempDir()
	return &moddedServer{t: t, host: newPackHost(t), dir: dir, d: openDir(t, dir)}
}

// prepare runs prepare for a Fabric 1.21.1 server with the pack and
// addons, returning the failure's reason, or "".
func (m *moddedServer) prepare(pack *runtimev1.Modpack, list ...runtimev1.Addon) (string, error) {
	m.t.Helper()
	opts := Options{Downloader: fetch.Downloader{Client: m.host.srv.Client()}, Resolver: accounts{}}
	opts.defaults()
	cfg := &runtimev1.Config{Server: runtimev1.ServerConfig{
		EULAAccepted: true,
		Software:     runtimev1.Software{Type: runtimev1.SoftwareFabric, Version: "1.21.1"},
		Game:         runtimev1.Game{MaxPlayers: 5},
		Addons:       list,
		Modpack:      pack,
		JVM:          runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorG1, HeapPercentage: 75},
		TimeZone:     "UTC", ProxyProtocol: runtimev1.ProxyProtocolNone,
		Configs: m.configs, Bootstrap: m.bootstrap,
	}}
	ri := &config.RuntimeInfo{Type: runtimev1.SoftwareFabric, Version: "1.21.1", LoaderVersion: "0.16.10", ServerJar: "/opt/qumine/server.jar"}
	opts.observe = func(dist.Progress) {}
	_, err := prepare(m.t.Context(), opts, cfg, &runtimev1.Access{}, ri, m.d)
	if err == nil {
		return "", nil
	}
	f, ok := errors.AsType[*failure](err)
	if !ok {
		m.t.Fatalf("prepare: %v is not a failure", err)
	}
	return f.reason, err
}

func (m *moddedServer) mustPrepare(pack *runtimev1.Modpack, list ...runtimev1.Addon) {
	m.t.Helper()
	if _, err := m.prepare(pack, list...); err != nil {
		m.t.Fatal(err)
	}
}

func (m *moddedServer) read(p string) string {
	b, err := os.ReadFile(filepath.Join(m.dir, p))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func (m *moddedServer) records(state, p string) bool {
	return strings.Contains(m.read(".qumine/"+state), `"`+p+`"`)
}

func TestPrepareInstallsModpackThenAddons(t *testing.T) {
	m := newModdedServer(t)
	packJar, addonJar := fabricJar(t, "packmod"), fabricJar(t, "extra")
	pack := m.host.pack(t, map[string][]byte{"mods/packmod.jar": packJar}, map[string][]byte{"config/packmod.toml": []byte("a = 1\n")})
	extra := m.host.addon("extra", addonJar)
	m.mustPrepare(pack, extra)
	if m.read("mods/packmod.jar") != string(packJar) || m.read("config/packmod.toml") != "a = 1\n" || m.read("mods/extra.jar") != string(addonJar) {
		t.Errorf("mods/ = %q, %q; config = %q", m.read("mods/packmod.jar"), m.read("mods/extra.jar"), m.read("config/packmod.toml"))
	}
	if !m.records("modpack.json", "mods/packmod.jar") || !m.records("addons.json", "mods/extra.jar") {
		t.Errorf("state: modpack %s, addons %s", m.read(".qumine/modpack.json"), m.read(".qumine/addons.json"))
	}
	// Move a mod from the pack to the addon list and back. Each handoff
	// must leave exactly one owner. Only remove extra in the last step.
	m.mustPrepare(nil, m.host.addon("packmod", packJar), extra)
	if m.read("mods/packmod.jar") != string(packJar) || m.records("modpack.json", "mods/packmod.jar") ||
		!m.records("addons.json", "mods/packmod.jar") || m.read("mods/extra.jar") != string(addonJar) {
		t.Fatal("removing the pack did not transfer its mod to the addon list")
	}
	m.mustPrepare(pack)
	if m.read("mods/extra.jar") != "<missing>" {
		t.Fatal("the removed addon is still installed")
	}
	if m.read("mods/packmod.jar") != string(packJar) || !m.records("modpack.json", "mods/packmod.jar") || m.records("addons.json", "mods/packmod.jar") {
		t.Fatal("the pack did not reclaim its mod from the addon list")
	}
}

// An addon added at a path the installed pack owns is the addons'
// conflict. Catch it on the fast path before changing any files.
func TestPrepareAddonConflictsWithTheModpack(t *testing.T) {
	m := newModdedServer(t)
	jar := fabricJar(t, "a")
	pack := m.host.pack(t, map[string][]byte{"mods/a.jar": jar}, nil)
	m.mustPrepare(pack)
	reason, err := m.prepare(pack, m.host.addon("a", jar))
	if reason != agentv1.ReasonAddonConflict || !strings.Contains(err.Error(), "mods/a.jar is installed by the modpack") {
		t.Fatalf("err = %v, want AddonConflict naming mods/a.jar", err)
	}
	if m.records("addons.json", "mods/a.jar") {
		t.Error("addons.json adopted the pack's file")
	}
}

func TestPrepareModpackCorruptState(t *testing.T) {
	m := newModdedServer(t)
	if err := m.d.WriteFile(".qumine/modpack.json", []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if reason, err := m.prepare(m.host.pack(t, nil, nil)); reason != agentv1.ReasonPrepareFailed {
		t.Errorf("err = %v, want PrepareFailed", err)
	}
}

// A snapshot check must detect a collision before an operator switches the
// selection, without adopting the user's file or creating agent metadata.
func TestCheckAgainstExistingVolume(t *testing.T) {
	t.Setenv("QUMINE_RUNTIME", "")
	host := newPackHost(t)
	dir := t.TempDir()
	dl := fetch.Downloader{Client: host.srv.Client()}
	spec := runtimev1.Config{Server: runtimev1.ServerConfig{
		EULAAccepted: true, Software: runtimev1.Software{Type: runtimev1.SoftwareFabric, Version: "1.21.1"},
		Game: runtimev1.Game{MaxPlayers: 10}, TimeZone: "UTC", ProxyProtocol: runtimev1.ProxyProtocolNone,
		JVM:     runtimev1.JVM{HeapPercentage: 75, GarbageCollector: runtimev1.GarbageCollectorG1},
		Modpack: host.pack(t, map[string][]byte{"mods/local.jar": fabricJar(t, "local")}, nil),
	}}
	writeJSON := func(name string, v any) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), name)
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	paths := config.Paths{Config: writeJSON("config.json", spec), RuntimeInfo: writeJSON("runtime.json",
		config.RuntimeInfo{Type: runtimev1.SoftwareFabric, Version: "1.21.1", LoaderVersion: "0.16.10", ServerJar: "server.jar"})}
	report, err := inspect(t.Context(), paths, "", dir, dl, false)
	if err != nil {
		t.Fatal(err)
	}
	if !report.WorldChecked {
		t.Fatal("snapshot was not checked")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("check changed empty world: %v %v", entries, err)
	}
	if err := os.Mkdir(filepath.Join(dir, "mods"), 0755); err != nil {
		t.Fatal(err)
	}
	mod := filepath.Join(dir, "mods", "local.jar")
	if err := os.WriteFile(mod, []byte("my mod"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := inspect(t.Context(), paths, "", dir, dl, false); err == nil || !strings.Contains(err.Error(), agentv1.ReasonModpackConflict) || !strings.Contains(err.Error(), "mods/local.jar") {
		t.Fatalf("unmanaged collision: %v", err)
	}
	spec.Server.Modpack = nil
	jar := fabricJar(t, "local")
	spec.Server.Addons = []runtimev1.Addon{host.addon("local", jar)}
	paths.Config = writeJSON("config.json", spec)
	if _, err := inspect(t.Context(), paths, "", dir, dl, false); err == nil || !strings.Contains(err.Error(), agentv1.ReasonAddonConflict) || !strings.Contains(err.Error(), "mods/local.jar") {
		t.Fatalf("individual addon collision: %v", err)
	}
	if got, err := os.ReadFile(mod); err != nil || string(got) != "my mod" || datadir.Exists(filepath.Join(dir, datadir.StateDir)) {
		t.Fatal("preflight mutated the snapshot")
	}
	if err := os.WriteFile(mod, jar, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := inspect(t.Context(), paths, "", dir, dl, false); err != nil || datadir.Exists(filepath.Join(dir, datadir.StateDir)) {
		t.Fatalf("identical addon should pass without adoption: %v", err)
	}

	// Startup applies the pack before addons. A dropped, unchanged pack
	// file will be gone by the time the replacement addon is installed.
	m := newModdedServer(t)
	old := fabricJar(t, "previous")
	pack := m.host.pack(t, map[string][]byte{"mods/local.jar": old}, nil)
	m.mustPrepare(pack)
	dl.Client = m.host.srv.Client()
	replacement := m.host.addon("local", fabricMetadata(t, `{"id":"local","depends":{"previous":"*"}}`))
	spec.Server.Addons = []runtimev1.Addon{replacement}
	downloads := func() int {
		m.host.mu.Lock()
		defer m.host.mu.Unlock()
		return m.host.requests[strings.TrimPrefix(replacement.URL, "https://cdn.example")]
	}
	pack.Exclude = []string{"mods/local.jar"}
	for _, candidate := range []*runtimev1.Modpack{nil, pack} {
		spec.Server.Modpack = candidate
		paths.Config = writeJSON("config.json", spec)
		before := downloads()
		report, err := inspect(t.Context(), paths, "", m.dir, dl, false)
		if err != nil {
			t.Fatalf("handoff from pack: %v", err)
		}
		if downloads() != before+1 || !slices.Equal(report.ModpackChanges.Remove, []string{"mods/local.jar"}) || report.Fabric.Inspected != 1 || len(report.Fabric.Warnings) != 1 || !strings.Contains(report.Fabric.Warnings[0], "missing Fabric dependency previous") {
			t.Fatalf("handoff downloads=%d changes=%+v fabric=%+v", downloads()-before, report.ModpackChanges, report.Fabric)
		}
		if m.read("mods/local.jar") != string(old) || !m.records("modpack.json", "mods/local.jar") {
			t.Fatal("preflight changed the installed pack")
		}
	}
	if err := m.d.WriteFile("mods/local.jar", []byte("edited"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := inspect(t.Context(), paths, "", m.dir, dl, false); err == nil || !strings.Contains(err.Error(), agentv1.ReasonAddonConflict) {
		t.Fatalf("handoff over edited mod: %v", err)
	}
	if downloads() != 2 || m.read("mods/local.jar") != "edited" {
		t.Fatal("conflict should preserve the edit and stop before downloading")
	}
}

func TestCheckModpackUpgrade(t *testing.T) {
	m := newModdedServer(t)
	dl := fetch.Downloader{Client: m.host.srv.Client()}
	jar := fabricJar(t, "core")
	first := m.host.pack(t, map[string][]byte{"mods/core.jar": jar, "mods/old.jar": fabricJar(t, "old")}, map[string][]byte{"config/local": []byte("default"), "config/update": []byte("v1")})
	check := func(dir string, pack *runtimev1.Modpack, extra ...runtimev1.Addon) *CheckReport {
		t.Helper()
		cfg := &runtimev1.Config{Server: runtimev1.ServerConfig{Software: runtimev1.Software{Type: runtimev1.SoftwareFabric, Version: "1.21.1"}, Modpack: pack, Addons: extra}}
		ri := &config.RuntimeInfo{Type: runtimev1.SoftwareFabric, Version: "1.21.1", LoaderVersion: "0.16.10", DataVersion: 5100}
		report, err := checkConfig(t.Context(), cfg, ri, nil, dir, dl, false)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	fresh := check("", first)
	if fresh.WorldChecked || !fresh.Fabric.Incomplete || len(fresh.Fabric.Unchecked) != 2 || fresh.ModpackChanges.DownloadBytes != fresh.Modpack.DownloadBytes || fresh.ModpackChanges.StagingBytes != fresh.Modpack.DownloadBytes+int64(len("defaultv1")) {
		t.Fatalf("fresh: %+v %+v", fresh.Fabric, fresh.ModpackChanges)
	}
	m.mustPrepare(first)
	write := func(name string, b []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(m.dir, name), b, 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("config/local", []byte("my edit"))
	if err := os.MkdirAll(filepath.Join(m.dir, "world"), 0755); err != nil {
		t.Fatal(err)
	}
	write("world/level.dat", levelDat(t))
	// The missing mod can be linked back from the verified cache.
	if err := os.Remove(filepath.Join(m.dir, "mods/core.jar")); err != nil {
		t.Fatal(err)
	}
	cached := check(m.dir, first)
	if cached.SavedDataVersion != 5023 || cached.Fabric.Inspected != 2 || !slices.Equal(cached.ModpackChanges.Add, []string{"mods/core.jar"}) || cached.ModpackChanges.StagingBytes != 0 || !slices.Equal(cached.ModpackChanges.Preserve, []string{"config/local"}) {
		t.Fatalf("cached: %+v %+v", cached, cached.ModpackChanges)
	}
	m.mustPrepare(first)
	next := m.host.pack(t, map[string][]byte{"mods/core.jar": jar}, map[string][]byte{"config/local": []byte("new"), "config/update": []byte("v2"), "mods/client.jar": fabricMetadata(t, `{"id":"client","environment":"client"}`)})
	extra := m.host.addon("other", fabricMetadata(t, `{"id":"core","depends":{"missing":"*","minecraft":"*","java":"*","fabricloader":"*"}}`))
	journal := m.read(".qumine/modpack.json")
	report := check(m.dir, next, extra)
	c := report.ModpackChanges
	if !slices.Equal(c.Add, []string{"mods/client.jar"}) || !slices.Equal(c.Remove, []string{"mods/old.jar"}) || !slices.Equal(c.Replace, []string{"config/update"}) || !slices.Equal(c.Preserve, []string{"config/local"}) || c.DownloadBytes != 0 {
		t.Fatalf("upgrade: %+v", c)
	}
	warnings := strings.Join(report.Fabric.Warnings, "\n")
	if report.Fabric.Incomplete || len(report.Fabric.Warnings) != 3 || !strings.Contains(warnings, "client-only") || !strings.Contains(warnings, "duplicate Fabric id core") || !strings.Contains(warnings, "missing Fabric dependency missing") {
		t.Fatal(warnings)
	}
	if m.read(".qumine/modpack.json") != journal || m.read("config/update") != "v1" || m.read("mods/old.jar") == "<missing>" || m.read("mods/client.jar") != "<missing>" {
		t.Fatal("check mutated the snapshot")
	}
	m.mustPrepare(next, extra)
	if m.read("config/local") != "my edit" || m.read("config/update") != "v2" || m.read("mods/old.jar") != "<missing>" || m.read("mods/client.jar") == "<missing>" {
		t.Fatal("applied changes differ from preview")
	}
}

// A library that the pack marks as not for servers comes once the addons are
// in place, as they may bring it, require it or go.
func TestLibrariesAfterAddons(t *testing.T) {
	needs := fabricMetadata(t, `{"id":"chipped","depends":{"athena":"*"}}`)
	athena, provider := fabricJar(t, "athena"), fabricMetadata(t, `{"id":"athena","version":"9"}`)
	pack := func(m *moddedServer, mod []byte) *runtimev1.Modpack {
		m.host.clientOnly = map[string]bool{"mods/athena.jar": true}
		return m.host.pack(t, map[string][]byte{"mods/pack.jar": mod, "mods/athena.jar": athena}, nil)
	}
	step := func(m *moddedServer, pack *runtimev1.Modpack, want []byte, list ...runtimev1.Addon) {
		t.Helper()
		if reason, err := m.prepare(pack, list...); reason != "" || err != nil {
			t.Fatal(reason, err)
		}
		if got := m.read("mods/athena.jar"); want == nil && got != "<missing>" || want != nil && got != string(want) {
			t.Errorf("with %d addons, mods/athena.jar has %d bytes, want %d", len(list), len(got), len(want))
		}
	}
	m := newModdedServer(t)
	p := pack(m, needs)
	step(m, p, nil, m.host.addon("other-name", provider))
	step(m, p, athena)
	// An addon at its very path, which goes again.
	step(m, p, provider, m.host.addon("athena", provider))
	step(m, p, athena)

	// An addon at its path that can't be had, which goes again.
	missing := m.host.addon("athena", provider)
	missing.URL += ".gone"
	if reason, err := m.prepare(p, missing); err == nil {
		t.Fatal("the addon was installed", reason)
	}
	step(m, p, athena)

	// The first start after v0.9.2, of a server that ran, brings an addon.
	m = newModdedServer(t)
	p = pack(m, fabricJar(t, "plain"))
	step(m, p, nil)
	if err := os.Remove(filepath.Join(m.dir, ".qumine/libraries.json")); err != nil {
		t.Fatal(err)
	}
	if err := m.d.WriteFile("world/level.dat", levelDat(t), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(m.dir, "world/level.dat"), at, at); err != nil {
		t.Fatal(err)
	}
	step(m, p, athena, m.host.addon("needs-it", needs))
}

func zipFile(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, _ := zw.Create(name)
		_, _ = w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// zipOf is a server ZIP with one mod and these server.properties.
func zipOf(m *moddedServer, properties string) *runtimev1.Modpack {
	m.t.Helper()
	pack := zipFile(m.t, map[string]string{"mods/a.jar": string(fabricJar(m.t, "a")), "server.properties": properties})
	return &runtimev1.Modpack{Format: runtimev1.ModpackServerZip, URL: m.host.put(pack), Checksum: "sha512:" + sha512Hex(pack)}
}

// A server ZIP names its world type in server.properties, which counts until
// the server has a world.
func TestPrepareNewWorldAsThePackAsks(t *testing.T) {
	const good, bad = "level-type=rwg2_continents\nallow-flight=true\nonline-mode=false\n", "level-type=two words\n"
	region := map[string]string{"world/region/r.0.0.mca": ""}
	for _, tc := range []struct {
		name, properties, reason, want string
		files                          map[string]string
	}{
		{name: "new", properties: good, want: "rwg2_continents"},
		{name: "beside a pack's own world files", properties: good, files: map[string]string{"world/datapacks/a.zip": "", "world/serverconfig/a.toml": ""}, want: "rwg2_continents"},
		{name: "a first start that died", properties: good, files: map[string]string{"world/region/r.0.0.mca": "", ".qumine/new-world.json": `{"startedAt":"2026-12-29T08:00:00Z"}`}, want: "rwg2_continents"},
		{name: "existing", properties: good, files: map[string]string{"world/level.dat": savedWorld}},
		{name: "existing, saved long ago", properties: good, files: map[string]string{"world/level.dat_old": savedWorld, ".qumine/new-world.json": `{"startedAt":"2026-12-29T08:00:00Z"}`}},
		{name: "damaged", properties: good, files: region, reason: agentv1.ReasonInvalidConfig},
		{name: "new, malformed", properties: bad, reason: agentv1.ReasonModpackInvalid},
		{name: "existing, malformed", properties: bad, files: map[string]string{"world/level.dat": savedWorld}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newModdedServer(t)
			for name, body := range tc.files {
				path := filepath.Join(m.dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			reason, err := m.prepare(zipOf(m, tc.properties))
			if reason != tc.reason {
				t.Fatalf("got %q (%v), want %q", reason, err, tc.reason)
			}
			if reason != "" {
				if _, err := os.Stat(filepath.Join(m.dir, "mods/a.jar")); err == nil {
					t.Error("a refused pack was installed")
				}
				return
			}
			got := props.Parse([]byte(m.read("server.properties")))
			if v, _ := got.Get("level-type"); v != tc.want {
				t.Errorf("level-type = %q, want %q", v, tc.want)
			}
			if v, _ := got.Get("online-mode"); v != "true" {
				t.Errorf("online-mode = %q", v)
			}
			// Only a server that creates its world may go on from its remains.
			if _, err := os.Stat(filepath.Join(m.dir, ".qumine", newWorldState)); (err == nil) != (tc.want != "") {
				t.Errorf("marked as creating its world: %v", err)
			}
		})
	}
}

// savedWorld is a level.dat from before data versions.
var savedWorld = func() string {
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	_, _ = z.Write([]byte("\x0a\x00\x00\x0a\x00\x04Data\x08\x00\x09LevelName\x00\x01w\x00\x00"))
	_ = z.Close()
	return buf.String()
}()

// Once the new world is saved, its remains are a damaged world.
func TestNewWorldIsForgottenOnceSaved(t *testing.T) {
	h := newHarness(t, vanillaServer)
	marker := filepath.Join(h.dataDir, ".qumine", newWorldState)
	h.start()
	h.waitReady()
	h.cancel()
	if code := h.wait(); code != 0 {
		t.Fatal(code)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the saved world still counts as new")
	}
	if err := os.Rename(filepath.Join(h.dataDir, "world/level.dat"), filepath.Join(h.dataDir, "world/uid.dat")); err != nil {
		t.Fatal(err)
	}
	h.start()
	if code := h.wait(); code != 1 {
		t.Fatalf("exit code %d in a damaged world", code)
	}
	if msg, _ := os.ReadFile(h.opts.Paths.Termination); !strings.Contains(string(msg), "world/uid.dat, but no level.dat") {
		t.Errorf("message %q", msg)
	}
}

// An uploaded server archive's world stays, whatever its folder is called and
// even if a crash left only level.dat_old: a pack must not start another beside
// it.
func TestPackKeepsTheUploadedWorld(t *testing.T) {
	for _, tc := range []struct {
		file   string
		reason string
	}{
		{"survival/level.dat", ""}, {"survival/level.dat_old", ""}, {"world/level.dat_old", ""},
		{"survival/playerdata/a.dat", agentv1.ReasonBootstrapFailed}, {"world/playerdata/a.dat", agentv1.ReasonInvalidConfig},
	} {
		t.Run(tc.file, func(t *testing.T) {
			m := newModdedServer(t)
			folder, _, _ := strings.Cut(tc.file, "/")
			archive := zipFile(t, map[string]string{
				"server.properties": "level-name=" + folder + "\nlevel-type=DEFAULT\nallow-flight=false\n",
				tc.file:             savedWorld, folder + "/region/r.0.0.mca": "terrain",
			})
			m.bootstrap = &runtimev1.Bootstrap{Archive: &runtimev1.Archive{URL: m.host.put(archive), Checksum: "sha512:" + sha512Hex(archive)}}
			reason, err := m.prepare(zipOf(m, "level-type=rwg2_continents\nallow-flight=true\n"))
			if reason != tc.reason {
				t.Fatalf("got %q (%v), want %q", reason, err, tc.reason)
			}
			if tc.reason != "" {
				return
			}
			if got := m.read("world/region/r.0.0.mca"); got != "terrain" {
				t.Errorf("the uploaded world is not the server's: %q", got)
			}
			got := props.Parse([]byte(m.read("server.properties")))
			for k, want := range map[string]string{"level-type": "DEFAULT", "allow-flight": "false"} {
				if v, _ := got.Get(k); v != want {
					t.Errorf("%s = %q, want %q", k, v, want)
				}
			}
		})
	}
}
