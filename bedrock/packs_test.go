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

// A dashboard checks an upload before any server uses it, then a selection
// from the stored results.
func TestInspect(t *testing.T) {
	const (
		script = `{"type":"script","language":"javascript","entry":"scripts/main.js","uuid":"e0a6b1a3-6d0e-4a51-8a4f-0f1f3f1c2d3e","version":[1,0,0]}`
		data   = `{"type":"data","uuid":"15bdde14-622e-468e-977b-7b8bea0f9ff0","version":[1,0,0]}`
		res    = `{"type":"resources","uuid":"0b0f4a0e-4c55-4a07-9f0b-0f1b6f6f2a11","version":[1,0,0]}`
		dep    = `{"uuid":"62d032d1-5e95-40e8-9f6c-ff77f677a7eb","version":[1,2,0]}`
	)
	inspect := func(manifest string) (*Archive, error) {
		t.Helper()
		f, err := os.CreateTemp(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		z := zip.NewWriter(f)
		for name, body := range map[string]string{"manifest.json": manifest, "scripts/main.js": "1", "texts/en_US.lang": "\ufeff## x\r\npack.name=Better Mobs\t## shown\r\n"} {
			w, err := z.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write([]byte(body))
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		return Inspect(t.Context(), f.Name())
	}
	pack := func(id, version, modules, deps string) string {
		return fmt.Sprintf(`{"format_version":2,"header":{"name":"pack.name","uuid":%q,"version":%s,"min_engine_version":[1,21,0]},"modules":[%s],"dependencies":[%s]}`, id, version, modules, deps)
	}
	const id, other = "a7294810-52a7-47b6-b612-c9ae1de331b9", "62d032d1-5e95-40e8-9f6c-ff77f677a7eb"
	api := func(version string) string { return `{"module_name":"@minecraft/server","version":"` + version + `"}` }

	got, err := inspect(pack(id, "[1,0,0]", data+","+script, api("2.0.0")+","+dep))
	if err != nil {
		t.Fatal(err)
	}
	if p := got.Packs[0]; p.Name != "Better Mobs" || p.Folder != "behavior_packs" || !p.Scripts || len(p.Modules) != 2 || len(p.ScriptAPIs) != 1 || len(p.Dependencies) != 1 || got.Entries != 3 || got.Bytes == 0 || got.Expanded == 0 {
		t.Fatalf("inspected %+v", got)
	}
	v3 := strings.NewReplacer(`"format_version":2`, `"format_version":3`, "[1,0,0]", `"1.0.0"`, "[1,21,0]", `"1.21.0"`).Replace(pack(id, "[1,0,0]", script, api("1.11.0")))
	if _, err := inspect(v3); err != nil {
		t.Errorf("format 3 with only scripts: %v", err)
	}
	for name, c := range map[string]struct{ manifest, want string }{
		"beta API":         {pack(id, "[1,0,0]", script, api("2.0.0-beta")), "only stable script APIs"},
		"no script file":   {pack(id, "[1,0,0]", strings.Replace(script, "main.js", "other.js", 1), ""), "no script file"},
		"script elsewhere": {pack(id, "[1,0,0]", strings.Replace(script, "scripts/main.js", "../main.js", 1), ""), "invalid script entry"},
		"mixed":            {pack(id, "[1,0,0]", res+","+script, ""), "mixes resources"},
		"own dependency":   {pack(id, "[1,0,0]", data, strings.Replace(dep, other, id, 1)), "invalid dependency"},
	} {
		if _, err := inspect(c.manifest); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}

	// The checks across archives must also work on a stored result.
	stored, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var first Archive
	if err := json.Unmarshal(stored, &first); err != nil {
		t.Fatal(err)
	}
	resources := func(version string) Archive {
		a, err := inspect(pack(other, version, res, ""))
		if err != nil {
			t.Fatal(err)
		}
		return *a
	}
	for _, version := range []string{"[1,2,0]", "[1,10,0]"} {
		if err := CheckSelection("1.26.71.1", []Archive{first, resources(version)}); err != nil {
			t.Errorf("dependency at %s: %v", version, err)
		}
	}
	big := resources("[1,2,0]")
	big.Bytes = maxDownload
	for name, c := range map[string]struct {
		game     string
		archives []Archive
		want     string
	}{
		"missing dependency": {"1.26.71.1", []Archive{first}, "requires " + other},
		"old dependency":     {"1.26.71.1", []Archive{first, resources("[1,1,9]")}, "1.2.0 or later"},
		"old game":           {"1.20.81.1", []Archive{first, resources("[1,2,0]")}, "requires Bedrock 1.21.0"},
		"twice":              {"1.26.71.1", []Archive{first, resources("[1,2,0]"), first}, "duplicate"},
		"too large":          {"1.26.71.1", []Archive{first, big}, "256 MiB"},
	} {
		if err := CheckSelection(c.game, c.archives); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}
