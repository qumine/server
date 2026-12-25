package catalog

import (
	"archive/zip"
	"bytes"
	"crypto/sha512"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

// Two equivalent worlds need one pack request. A transient failure must
// not be reported as an incompatible version, or remembered on a retry.
func TestPreview(t *testing.T) { synctest.Test(t, testPreview) }

func testPreview(t *testing.T) {
	const host = "https://files.example"
	_, archive := pinFixture(t, "trial.mrpack", "modrinth.index.json", pinIndex)
	broken := truncatedPack(t)
	var downloads atomic.Int32
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/down":
			http.Error(w, "temporary", http.StatusForbidden)
		case "/closed":
			panic(http.ErrAbortHandler)
		case "/cut":
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write(archive[:10])
		case "/broken":
			_, _ = w.Write(broken)
		default:
			downloads.Add(1)
			_, _ = w.Write(archive)
		}
	}))
	build := func(name string) input {
		item := previewInput(name, runtimev1.Software{Type: runtimev1.SoftwareFabric, Version: "1.21.1"})
		item.Server.Modpack = &runtimev1.Modpack{URL: host + "/test", Checksum: fmt.Sprintf("sha512:%x", sha512.Sum512(archive))}
		return item
	}
	items := []input{build("one"), build("two"), build("wrong-game"), build("retry"), build("older-world"), build("closed"), build("cut"), build("broken-pack")}
	items[1].Server.Game.MOTD = "a different world"
	items[2].Server.Software.Version = "1.21.5"
	items[3].Server.Modpack.URL = host + "/down"
	items[4].Runtime.DataVersion = 5023
	items[5].Server.Modpack.URL = host + "/closed"
	items[6].Server.Modpack.URL = host + "/cut"
	items[7].Server.Modpack = &runtimev1.Modpack{Format: runtimev1.ModpackServerZip, URL: host + "/broken", Checksum: fmt.Sprintf("sha512:%x", sha512.Sum512(broken))}
	items[7].Server.Software.LoaderVersion = "0.20.1"
	data, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "worlds.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	p := Preview{Versions: "../" + VersionsFile, JSON: true}
	p.Downloader.Client = srv.Client()
	var out bytes.Buffer
	if err := p.Run(t.Context(), []string{path}, &out); err == nil {
		t.Fatal("reported a clean upgrade")
	}
	var results []result
	if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != len(items) {
		t.Fatalf("report: %s (%v)", &out, err)
	}
	for i, want := range []string{"compatible", "compatible", "blocked", "unverified", "blocked", "unverified", "unverified", "blocked"} {
		if results[i].Status != want || results[i].Name != items[i].Name {
			t.Errorf("%d: %+v", i, results[i])
		}
	}
	if !strings.Contains(results[7].Reason, "unexpected EOF") {
		t.Errorf("a broken pack: %s", results[7].Reason)
	}
	if results[0].Proposed.LoaderVersion != "0.20.1" || !strings.Contains(results[4].Reason, "5023") || downloads.Load() != 2 {
		t.Fatalf("report: %s, requests: %d", &out, downloads.Load())
	}
}

// The Operator keeps a server on the software it already runs when an
// administrator deprecates or removes it, and refuses it for any other. No
// case needs the network: the running image has its own pins.
func TestPreviewWithdrawnSoftware(t *testing.T) {
	dir := t.TempDir()
	const java, newer, native = "r/server@sha256:01", "r/server@sha256:02", "r/server@sha256:03"
	catalog := func(images ...imageEntry) string {
		cat := catalogFile{Kind: "MinecraftRuntimeCatalog"}
		cat.Spec.Images = slices.Concat(images, []imageEntry{{Type: "Paper", Version: "1.21.11", Image: java, DataVersion: 4671}})
		data, err := json.Marshal(cat)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, fmt.Sprintf("catalog-%d.yaml", len(images)))
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	removed := catalog()
	deprecated := catalog(imageEntry{Type: "Paper", Version: "26.3", Image: newer, DataVersion: 5023, Build: "277", Deprecated: true},
		imageEntry{Type: "Bedrock", Version: "1.26.60.2", Image: native, Deprecated: true})

	paper := runtimev1.Runtime{Type: runtimev1.SoftwarePaper, Version: "26.3", Build: "277", DataVersion: 5023, Image: java}
	unbundled := paper
	unbundled.Build = "250"
	bedrock := runtimev1.Runtime{Type: runtimev1.SoftwareBedrock, Version: "1.26.60.2", Image: native}
	vanilla := runtimev1.Runtime{Type: runtimev1.SoftwareVanilla, Version: "26.3", DataVersion: 5023, Image: java}
	for _, tc := range []struct {
		name, catalog string
		running       runtimev1.Runtime
		selected      runtimev1.Software
		image         string // proposed if compatible
		want          string // reason if blocked
	}{
		{"deprecated, running", deprecated, paper, runtimev1.Software{Type: "Paper", Version: "26.3"}, newer, ""},
		{"deprecated, running with its build pinned", deprecated, unbundled, runtimev1.Software{Type: "Paper", Version: "26.3", Build: "250"}, java, ""},
		{"deprecated, running and no longer bundled", deprecated, bedrock, runtimev1.Software{Type: "Bedrock", Version: "1.26.60.2"}, native, ""},
		{"deprecated, newly selected", deprecated, vanilla, runtimev1.Software{Type: "Paper", Version: "26.3"}, "", "deprecated"},
		{"deprecated, another build selected", deprecated, paper, runtimev1.Software{Type: "Paper", Version: "26.3", Build: "250"}, "", "deprecated"},
		{"removed, running", removed, paper, runtimev1.Software{Type: "Paper", Version: "26.3"}, java, ""},
		{"removed, running and no longer bundled", removed, bedrock, runtimev1.Software{Type: "Bedrock", Version: "1.26.60.2"}, native, ""},
		{"removed, newly selected", removed, vanilla, runtimev1.Software{Type: "Paper", Version: "26.3"}, "", "no eligible image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := previewInput(tc.name, tc.selected)
			in.Runtime = tc.running
			data, err := json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(file, data, 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err = Preview{Versions: "../" + VersionsFile, Catalog: tc.catalog, JSON: true}.Run(t.Context(), []string{file}, &out)
			var got []result
			if jerr := json.Unmarshal(out.Bytes(), &got); jerr != nil || len(got) != 1 {
				t.Fatalf("report %s: %v", &out, jerr)
			}
			if tc.image == "" {
				if err == nil || got[0].Status != "blocked" || !strings.Contains(got[0].Reason, tc.want) {
					t.Errorf("%+v, want blocked: %s", got[0], tc.want)
				}
				return
			}
			if p := got[0].Proposed; err != nil || p.Version != tc.running.Version || p.Build != tc.running.Build || p.Image != tc.image || p.InstallSHA256 == strings.Repeat("0", 64) {
				t.Errorf("%+v, %v", got[0], err)
			}
		})
	}
}

// previewInput is a complete configuration for sw.
func previewInput(name string, sw runtimev1.Software) input {
	in := input{Name: name}
	in.Server.Software = sw
	in.Server.Game.MaxPlayers = 5
	in.Server.TimeZone = "UTC"
	in.Server.ProxyProtocol = runtimev1.ProxyProtocolNone
	in.Server.JVM = runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorG1, HeapPercentage: 75}
	return in
}

// truncatedPack is a server ZIP whose compressed manifest ends early, so
// reading it fails like an interrupted download does.
func truncatedPack(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	z := zip.NewWriter(&data)
	if _, err := z.Create("mods/"); err != nil {
		t.Fatal(err)
	}
	w, err := z.CreateRaw(&zip.FileHeader{Name: "manifest.json", Method: zip.Deflate, CompressedSize64: 1, UncompressedSize64: 100})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte{0}); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}
