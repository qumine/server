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
		item := input{Name: name}
		item.Server.Software = runtimev1.Software{Type: runtimev1.SoftwareFabric, Version: "1.21.1"}
		item.Server.Game.MaxPlayers = 5
		item.Server.TimeZone = "UTC"
		item.Server.ProxyProtocol = runtimev1.ProxyProtocolNone
		item.Server.JVM = runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorG1, HeapPercentage: 75}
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
