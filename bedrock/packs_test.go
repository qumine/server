package bedrock

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
)

const manifestJSON = `{"format_version":2,"header":{"name":"Demo","uuid":"a7294810-52a7-47b6-b612-c9ae1de331b9","version":"1.0.0","min_engine_version":[1,20,0]},"modules":[{"type":"data","uuid":"15bdde14-622e-468e-977b-7b8bea0f9ff0","version":[1,0,0]}]}`

// Leave a manually installed activation in place throughout an upgrade,
// including on a rejected update and subsequent removal.
func TestManagedPacks(t *testing.T) {
	dir, err := datadir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	const list = world + "/world_behavior_packs.json"
	const manual = `[{"pack_id":"a2a32371-f382-4b5d-b0ca-d17813b7421d","version":[1,2,3],"subpack":"local"}]`
	if err := dir.WriteFile(list, []byte(manual), 0644); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		b, err := dir.Root().ReadFile(list)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := json.Compact(&out, b); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	assets := map[string][]byte{}
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := assets[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	defer host.Close()
	pin := func(manifest, path string) runtimev1.BedrockPack {
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		f, err := z.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(manifest)); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
		assets["/"+id] = buf.Bytes()
		return runtimev1.BedrockPack{URL: host.URL + "/" + id, Checksum: "sha256:" + id}
	}
	apply := func(spec ...runtimev1.BedrockPack) error {
		p, err := Check(t.Context(), dir, &fetch.Downloader{Client: host.Client()}, "1.26.71.1", spec)
		if err != nil {
			return err
		}
		defer p.Close()
		return p.Apply(dir, t.TempDir())
	}
	first := pin(manifestJSON, "pack/manifest.json")
	if err := apply(first); err != nil {
		t.Fatal(err)
	}
	active := read()
	if !strings.Contains(active, `"subpack":"local"`) || !strings.Contains(active, `"version":[1,0,0]`) {
		t.Fatalf("unexpected activations %s", active)
	}
	badSum := first
	badSum.Checksum = "sha256:" + strings.Repeat("0", 64)
	missing := strings.TrimSuffix(manifestJSON, "}") + `,"dependencies":[{"uuid":"62d032d1-5e95-40e8-9f6c-ff77f677a7eb","version":[1,0,0]}]}`
	for _, bad := range []runtimev1.BedrockPack{badSum, pin(missing, "manifest.json"), pin(manifestJSON, "../manifest.json"), pin(strings.ReplaceAll(manifestJSON, "[1,20,0]", "[1,99,0]"), "manifest.json"), pin(strings.ReplaceAll(manifestJSON, `"data"`, `"script"`), "manifest.json")} {
		if err := apply(bad); err == nil || read() != active {
			t.Fatalf("bad archive changed existing world or was accepted: %v", err)
		}
	}
	if err := apply(first, pin(manifestJSON, "other/manifest.json")); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected a duplicate UUID error, got %v", err)
	}
	if err := apply(first, first); err == nil || !strings.Contains(err.Error(), "archive 2: duplicate") {
		t.Fatalf("expected a duplicate archive error, got %v", err)
	}
	second := pin(strings.ReplaceAll(manifestJSON, "1.0.0", "2.0.0"), "manifest.json")
	if err := apply(second); err != nil || !strings.Contains(read(), `"version":[2,0,0]`) {
		t.Fatalf("upgrade: %s %v", read(), err)
	}
	if err := apply(); err != nil || read() != manual {
		t.Fatalf("uninstall: %s %v", read(), err)
	}
	if err := dir.WriteFile(world+"/behavior_packs/custom/manifest.json", []byte(manifestJSON), 0644); err != nil {
		t.Fatal(err)
	}
	if err := apply(first); err == nil {
		t.Fatal("activated a colliding world-local pack")
	}
	if err := os.Symlink("../../.qumine", dir.Path+"/worlds/world/resource_packs"); err != nil {
		t.Fatal(err)
	}
	if err := apply(pin(strings.ReplaceAll(manifestJSON, `"data"`, `"resources"`), "manifest.json")); err == nil {
		t.Fatal("followed a symlink at the pack root")
	}
}

func TestPackDownloadIsRetried(t *testing.T) {
	var pack bytes.Buffer
	z := zip.NewWriter(&pack)
	f, err := z.Create("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte(manifestJSON))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	spec := []runtimev1.BedrockPack{{URL: "https://files.example/pack", Checksum: fmt.Sprintf("sha256:%x", sha256.Sum256(pack.Bytes()))}}
	for status, want := range map[int]int{http.StatusServiceUnavailable: 2, http.StatusNotFound: 1} {
		synctest.Test(t, func(t *testing.T) {
			requests := 0
			host := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if requests++; requests == 1 {
					w.WriteHeader(status)
					return
				}
				_, _ = w.Write(pack.Bytes())
			}))
			p, err := Check(t.Context(), nil, &fetch.Downloader{Client: host.Client()}, "1.26.71.1", spec)
			p.Close()
			if requests != want || (err == nil) != (want == 2) {
				t.Errorf("HTTP %d first: %d requests, %v", status, requests, err)
			}
		})
	}
}
