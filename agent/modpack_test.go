package agent

import (
	"archive/zip"
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
)

// packHost serves packs, their files and addons at https://cdn.example/.
type packHost struct {
	srv   *httptest.Server
	mu    sync.Mutex
	files map[string][]byte
}

func newPackHost(t *testing.T) *packHost {
	h := &packHost{files: map[string][]byte{}}
	h.srv = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		b, ok := h.files[r.URL.Path]
		h.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(h.srv.Close)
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
		entries = append(entries, map[string]any{"path": p, "hashes": map[string]string{"sha512": sha512Hex(b)},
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

// fabricJar is a Fabric mod jar.
func fabricJar(t *testing.T, id string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("fabric.mod.json")
	_, _ = w.Write([]byte(`{"id":"` + id + `"}`))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type moddedServer struct {
	t    *testing.T
	host *packHost
	dir  string
	d    *datadir.Dir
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
	}}
	ri := &config.RuntimeInfo{Type: runtimev1.SoftwareFabric, Version: "1.21.1", LoaderVersion: "0.16.10", ServerJar: "/opt/qumine/server.jar"}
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

// An addon at a path of the pack is the pack's conflict, before anything
// is installed, even with the same content.
func TestPrepareModpackConflictsWithAnAddon(t *testing.T) {
	m := newModdedServer(t)
	jar := fabricJar(t, "a")
	pack := m.host.pack(t, map[string][]byte{"mods/a.jar": jar}, nil)
	reason, err := m.prepare(pack, m.host.addon("a", jar))
	if reason != agentv1.ReasonModpackConflict || !strings.Contains(err.Error(), "mods/a.jar") {
		t.Fatalf("err = %v, want ModpackConflict naming mods/a.jar", err)
	}
	if m.read("mods/a.jar") != "<missing>" {
		t.Error("mods/a.jar installed despite the conflict")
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

func TestPrepareModpackFailures(t *testing.T) {
	t.Run("checksum", func(t *testing.T) {
		m := newModdedServer(t)
		pack := m.host.pack(t, nil, nil)
		pack.Checksum = "sha512:" + strings.Repeat("0", 128)
		if reason, err := m.prepare(pack); reason != agentv1.ReasonModpackChecksumMismatch {
			t.Errorf("err = %v, want ModpackChecksumMismatch", err)
		}
	})
	t.Run("download", func(t *testing.T) {
		m := newModdedServer(t)
		pack := &runtimev1.Modpack{URL: "https://cdn.example/missing.mrpack", Checksum: "sha512:" + strings.Repeat("0", 128)}
		if reason, err := m.prepare(pack); reason != agentv1.ReasonModpackDownloadFailed {
			t.Errorf("err = %v, want ModpackDownloadFailed", err)
		}
	})
	t.Run("other loader", func(t *testing.T) {
		m := newModdedServer(t)
		ix := `{"formatVersion":1,"game":"minecraft","versionId":"1","name":"P","files":[],"dependencies":{"minecraft":"1.21.1","neoforge":"21.1.77"}}`
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.Create("modrinth.index.json")
		_, _ = w.Write([]byte(ix))
		zw.Close()
		pack := &runtimev1.Modpack{URL: m.host.put(buf.Bytes()), Checksum: "sha512:" + sha512Hex(buf.Bytes())}
		if reason, err := m.prepare(pack); reason != agentv1.ReasonModpackIncompatible {
			t.Errorf("err = %v, want ModpackIncompatible", err)
		}
	})
	t.Run("local state", func(t *testing.T) {
		m := newModdedServer(t)
		if err := m.d.WriteFile(".qumine/modpack.json", []byte("{"), 0o644); err != nil {
			t.Fatal(err)
		}
		if reason, err := m.prepare(m.host.pack(t, nil, nil)); reason != agentv1.ReasonPrepareFailed {
			t.Errorf("err = %v, want PrepareFailed", err)
		}
	})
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
	spec.Server.Addons = []runtimev1.Addon{m.host.addon("local", jar)}
	pack.Exclude = []string{"mods/local.jar"}
	for _, candidate := range []*runtimev1.Modpack{nil, pack} {
		spec.Server.Modpack = candidate
		paths.Config = writeJSON("config.json", spec)
		if _, err := inspect(t.Context(), paths, "", m.dir, dl, false); err != nil {
			t.Fatalf("handoff from pack: %v", err)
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
}
