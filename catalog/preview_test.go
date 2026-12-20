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

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

// Two equivalent worlds need one pack request. A transient failure must
// not be reported as an incompatible version, or remembered on a retry.
func TestPreview(t *testing.T) {
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	w, _ := z.Create("modrinth.index.json")
	fmt.Fprint(w, `{"formatVersion":1,"game":"minecraft","versionId":"1","name":"Trial","dependencies":{"minecraft":"1.21.1","fabric-loader":"0.20.1"},"files":[]}`)
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	var downloads atomic.Int32
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/down" {
			http.Error(w, "temporary", http.StatusForbidden)
			return
		}
		downloads.Add(1)
		_, _ = w.Write(archive.Bytes())
	}))
	defer host.Close()
	build := func(name string) input {
		item := input{Name: name}
		item.Server.Software = runtimev1.Software{Type: runtimev1.SoftwareFabric, Version: "1.21.1"}
		item.Server.Game.MaxPlayers = 5
		item.Server.TimeZone = "UTC"
		item.Server.ProxyProtocol = runtimev1.ProxyProtocolNone
		item.Server.JVM = runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorG1, HeapPercentage: 75}
		item.Server.Modpack = &runtimev1.Modpack{URL: host.URL + "/test", Checksum: fmt.Sprintf("sha512:%x", sha512.Sum512(archive.Bytes()))}
		return item
	}
	items := []input{build("one"), build("two"), build("wrong-game"), build("retry"), build("older-world")}
	items[1].Server.Game.MOTD = "a different world"
	items[2].Server.Software.Version = "1.21.5"
	items[3].Server.Modpack.URL = host.URL + "/down"
	items[4].Runtime.DataVersion = 5023
	data, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "worlds.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	p := Preview{Versions: "../" + VersionsFile, JSON: true}
	p.Downloader.Client = host.Client()
	var out bytes.Buffer
	if err := p.Run(t.Context(), []string{path}, &out); err == nil {
		t.Fatal("reported a clean upgrade")
	}
	var results []result
	if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != len(items) {
		t.Fatalf("report: %s (%v)", &out, err)
	}
	for i, want := range []string{"compatible", "compatible", "blocked", "unverified", "blocked"} {
		if results[i].Status != want || results[i].Name != items[i].Name {
			t.Fatalf("%d: %+v", i, results[i])
		}
	}
	if results[0].Proposed.LoaderVersion != "0.20.1" || !strings.Contains(results[4].Reason, "5023") || downloads.Load() != 2 {
		t.Fatalf("report: %s, requests: %d", &out, downloads.Load())
	}
}
