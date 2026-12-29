package mrpack

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"testing"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

type entry struct {
	name string
	body string
	mode fs.FileMode // 0: a regular file
}

// buildZip writes entries into a zip, the index first when it is not nil.
func buildZip(t testing.TB, index any, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if index != nil {
		data, ok := index.([]byte)
		if !ok {
			var err error
			if data, err = json.Marshal(index); err != nil {
				t.Fatal(err)
			}
		}
		w, err := zw.Create(IndexName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Store}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		// Limit tests use hundreds of thousands of empty files. Their CRC
		// and sizes are already zero, so no data descriptor is needed.
		if e.body == "" && e.mode == 0 {
			if _, err := zw.CreateRaw(h); err != nil {
				t.Fatal(err)
			}
			continue
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func open(b []byte) (*Pack, error) { return Open(bytes.NewReader(b), int64(len(b))) }

var hashA = strings.Repeat("ab", 64)

func file(path string) map[string]any {
	return map[string]any{
		"path":      path,
		"hashes":    map[string]any{"sha1": strings.Repeat("0", 40), "sha512": hashA},
		"downloads": []any{"https://cdn.modrinth.com/data/x/versions/y/" + path},
		"fileSize":  5,
	}
}

// other is file with other content.
func other(path string) map[string]any {
	f := file(path)
	f["hashes"] = map[string]any{"sha512": strings.Repeat("cd", 64)}
	return f
}

func index(loader, version string, files ...map[string]any) map[string]any {
	if files == nil {
		files = []map[string]any{}
	}
	return map[string]any{
		"formatVersion": 1, "game": "minecraft", "versionId": "1.2.3", "name": "Test Pack", "summary": "s",
		"files":        files,
		"dependencies": map[string]any{"minecraft": "1.21.1", loader: version},
	}
}

func TestOpenValidPacks(t *testing.T) {
	for _, c := range []struct {
		key, version string
		want         runtimev1.SoftwareType
	}{
		{"fabric-loader", "0.16.10", runtimev1.SoftwareFabric},
		{"quilt-loader", "0.30.2", runtimev1.SoftwareQuilt},
		{"neoforge", "21.1.77", runtimev1.SoftwareNeoForge},
	} {
		t.Run(string(c.want), func(t *testing.T) {
			mod := file("mods/a.jar")
			mod["hashes"] = map[string]any{"sha512": strings.ToUpper(hashA)}
			ix := index(c.key, c.version, mod, file("config/b.toml"))
			p, err := open(buildZip(t, ix,
				entry{name: "overrides/", mode: fs.ModeDir | 0o755},
				entry{name: "overrides/config/c.toml", body: "c"},
				entry{name: "client-overrides/options.txt", body: "client only"},
			))
			if err != nil {
				t.Fatal(err)
			}
			got := p.Index()
			if got.Name != "Test Pack" || got.VersionID != "1.2.3" {
				t.Errorf("index = %+v", got)
			}
			if len(got.Files) != 2 || got.Files[0].Path != "mods/a.jar" || got.Files[0].SHA512 != hashA ||
				got.Files[0].Size != 5 || got.Files[0].Server != EnvRequired || len(got.Files[0].Downloads) != 1 {
				t.Errorf("files = %+v", got.Files)
			}
			sw, lv, err := got.Loader()
			if err != nil || sw != c.want || lv != c.version {
				t.Errorf("Loader() = %q, %q, %v", sw, lv, err)
			}
			if got.Dependencies["minecraft"] != "1.21.1" {
				t.Errorf("dependencies = %v", got.Dependencies)
			}
			var rels []string
			if err := p.Overrides(func(rel string, _ *zip.File) error { rels = append(rels, rel); return nil }); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(rels, []string{"config/c.toml"}) {
				t.Errorf("overrides = %q", rels)
			}
		})
	}
}

// mutate returns a valid one-file index changed by fn.
func mutate(fn func(ix, f map[string]any)) map[string]any {
	f := file("mods/a.jar")
	ix := index("fabric-loader", "0.16.10", f)
	fn(ix, f)
	return ix
}

func TestOpenRefusesBadIndexes(t *testing.T) {
	for _, c := range []struct {
		name  string
		index any
	}{
		{"formatVersion 2", mutate(func(ix, _ map[string]any) { ix["formatVersion"] = 2 })},
		{"no formatVersion", mutate(func(ix, _ map[string]any) { delete(ix, "formatVersion") })},
		{"game x", mutate(func(ix, _ map[string]any) { ix["game"] = "x" })},
		{"no sha512", mutate(func(_, f map[string]any) { f["hashes"] = map[string]any{"sha1": strings.Repeat("0", 40)} })},
		{"non-hex sha512", mutate(func(_, f map[string]any) { f["hashes"] = map[string]any{"sha512": "zz" + hashA[2:]} })},
		{"http download", mutate(func(_, f map[string]any) { f["downloads"] = []any{"http://cdn.modrinth.com/a.jar"} })},
		{"no host", mutate(func(_, f map[string]any) { f["downloads"] = []any{"https:///a.jar"} })},
		{"userinfo", mutate(func(_, f map[string]any) { f["downloads"] = []any{"https://u:p@cdn.modrinth.com/a.jar"} })},
		{"unparseable", mutate(func(_, f map[string]any) { f["downloads"] = []any{"https://cdn.modrinth.com/%zz"} })},
		{"long URL", mutate(func(_, f map[string]any) {
			f["downloads"] = []any{"https://cdn.modrinth.com/" + strings.Repeat("a", MaxURLLength-24)}
		})},
		{"no downloads", mutate(func(_, f map[string]any) { f["downloads"] = []any{} })},
		{"9 downloads", mutate(func(_, f map[string]any) {
			var d []any
			for i := range 9 {
				d = append(d, fmt.Sprintf("https://m%d.example/a.jar", i))
			}
			f["downloads"] = d
		})},
		{"no fileSize", mutate(func(_, f map[string]any) { delete(f, "fileSize") })},
		{"negative fileSize", mutate(func(_, f map[string]any) { f["fileSize"] = -1 })},
		{"fileSize over 1 GiB", mutate(func(_, f map[string]any) { f["fileSize"] = MaxFileBytes + 1 })},
		{"bad env", mutate(func(_, f map[string]any) { f["env"] = map[string]any{"server": "maybe"} })},
		{"unsafe path", mutate(func(_, f map[string]any) { f["path"] = "../escape.jar" })},
		{"backslash traversal", mutate(func(_, f map[string]any) { f["path"] = `mods\..\..\escape.jar` })},
		{"mixed traversal", mutate(func(_, f map[string]any) { f["path"] = `mods/..\../escape.jar` })},
		{"leading backslash", mutate(func(_, f map[string]any) { f["path"] = `\escape.jar` })},
		{"network share", mutate(func(_, f map[string]any) { f["path"] = `\\host\share\a.jar` })},
		{"drive letter", mutate(func(_, f map[string]any) { f["path"] = `C:\mods\a.jar` })},
		{"empty segment", mutate(func(_, f map[string]any) { f["path"] = `mods\\a.jar` })},
		{"other content at the same path", index("fabric-loader", "1", file("mods/a.jar"), other("mods/a.jar"))},
		{"other content at the same path, in both notations", index("fabric-loader", "1", file("mods/a.jar"), other(`mods\a.jar`))},
		{"file and directory", index("fabric-loader", "1", file("config/x"), file("config/x/y.toml"))},
		{"invalid UTF-8", []byte("{\"formatVersion\":1,\"game\":\"minecraft\",\"name\":\"\xff\",\"files\":[]}")},
		{"data after the object", []byte(`{"formatVersion":1,"game":"minecraft","files":[]} {}`)},
		{"not JSON", []byte(`{`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := open(buildZip(t, c.index))
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
	// The reason reaches the message.
	_, err := open(buildZip(t, mutate(func(_, f map[string]any) { f["path"] = "mods/../a.jar" })))
	if want := `files[0] ("mods/../a.jar"): path "mods/../a.jar" has an empty, . or .. segment`; err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("err = %v, want it to end in %s", err, want)
	}
	// The longest URL is fine.
	ok := mutate(func(_, f map[string]any) {
		f["downloads"] = []any{"https://cdn.modrinth.com/" + strings.Repeat("a", MaxURLLength-25)}
	})
	if _, err := open(buildZip(t, ok)); err != nil {
		t.Errorf("URL of %d characters: %v", MaxURLLength, err)
	}
}

func TestOpenRefusesBadZips(t *testing.T) {
	ix := index("fabric-loader", "1")
	for _, c := range []struct {
		name string
		zip  []byte
	}{
		{"not a zip", []byte("PK\x03\x04 nonsense")},
		{"no index", buildZip(t, nil, entry{name: "overrides/a.txt"})},
		{"index is a directory", buildZip(t, nil, entry{name: IndexName, mode: fs.ModeDir | 0o755})},
		{"symlink override", buildZip(t, ix, entry{name: "overrides/mods", body: "/etc", mode: fs.ModeSymlink | 0o777})},
		{"duplicate entry", buildZip(t, ix, entry{name: "overrides/a.txt"}, entry{name: "overrides/a.txt"})},
		{"escaping entry", buildZip(t, ix, entry{name: "overrides/../../x"})},
		{"backslash traversal", buildZip(t, ix, entry{name: `overrides\..\..\x`})},
		{"mixed traversal", buildZip(t, ix, entry{name: `overrides/..\../x`})},
		{"backslash traversal outside the overrides", buildZip(t, ix, entry{name: `..\x`})},
		{"leading backslash", buildZip(t, ix, entry{name: `\x`})},
		{"drive letter override", buildZip(t, ix, entry{name: `overrides\C:\x`})},
		{"empty segment", buildZip(t, ix, entry{name: `overrides\a\\b`})},
		{"duplicate entry in both notations", buildZip(t, ix, entry{name: "overrides/a.txt"}, entry{name: `overrides\a.txt`})},
		{"backslash symlink", buildZip(t, ix, entry{name: `overrides\mods`, body: "/etc", mode: fs.ModeSymlink | 0o777})},
		{"index in both notations", buildZip(t, index("fabric-loader", "1", file("config/a.toml")), entry{name: `overrides\config\a.toml`})},
		{"unsafe override", buildZip(t, ix, entry{name: "overrides/a//b"})},
		{"override and file", buildZip(t, index("fabric-loader", "1", file("config/a.toml")), entry{name: "server-overrides/config/a.toml"})},
		{"override over a file's directory", buildZip(t, index("fabric-loader", "1", file("config/a/b.toml")), entry{name: "overrides/config/a"})},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := open(c.zip); !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

// Packs that harmless mistakes of the tools that made them left odd.
func TestOpenTolerates(t *testing.T) {
	// The Farm 2.0.0 was zipped on Windows. The names are taken as paths once,
	// never decoded: these two are odd file names, not a way out.
	twice := file("mods/twice.jar")
	twice["env"], twice["fileSize"] = map[string]any{"server": "unsupported"}, 4
	ix := index("forge", "1.21.1-52.0.1-1.21.1", file(`mods\a.jar`), twice, file("mods/twice.jar"), file("mods/%2e%2e%2fb.jar"), file("mods/..%5cc.jar"))
	p, err := open(buildZip(t, ix,
		entry{name: `overrides\`},
		entry{name: `overrides\config\`},
		entry{name: `overrides\config\c.toml`, body: "c"},
		entry{name: `client-overrides\options.txt`, body: "client only"},
		entry{name: `server-overrides/config\d.toml`, body: "d"},
	))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range p.Index().Files {
		got = append(got, fmt.Sprintf("%s %s %d", f.Path, f.Server, f.Size))
	}
	// A server needs a file listed twice if either entry says so.
	if want := []string{"mods/a.jar required 5", "mods/twice.jar required 5", "mods/%2e%2e%2fb.jar required 5", "mods/..%5cc.jar required 5"}; !slices.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
	var rels []string
	_ = p.Overrides(func(rel string, _ *zip.File) error { rels = append(rels, rel); return nil })
	if !slices.Equal(rels, []string{"config/c.toml", "config/d.toml"}) {
		t.Errorf("overrides = %q", rels)
	}
	// HeroPack-Verse names Forge as Maven does.
	for version, want := range map[string]string{"1.21.1-52.0.1-1.21.1": "52.0.1", "1.21.1-52.0.1": "52.0.1", "52.0.1": "52.0.1", "1.20.1-52.0.1": "1.20.1-52.0.1"} {
		ix := &Index{Dependencies: map[string]string{"minecraft": "1.21.1", "forge": version}}
		if _, v, err := ix.Loader(); err != nil || v != want {
			t.Errorf("Forge %q = %q, %v, want %q", version, v, err, want)
		}
	}
}

func TestOpenLimits(t *testing.T) {
	// Use one valid index at both limits. JSON trailing space counts
	// towards the byte limit and avoids constructing a second huge string.
	files := make([]map[string]any, MaxFiles+1)
	for i := range files {
		files[i] = file(fmt.Sprintf("mods/m%d.jar", i))
	}
	data, err := json.Marshal(index("fabric-loader", "1", files[:MaxFiles]...))
	if err != nil || len(data) > MaxIndexBytes {
		t.Fatalf("building index: %v (%d bytes)", err, len(data))
	}
	data = append(data, bytes.Repeat([]byte(" "), MaxIndexBytes-len(data))...)
	if _, err := open(buildZip(t, data)); err != nil {
		t.Fatalf("at both index limits: %v", err)
	}
	if _, err := open(buildZip(t, append(data, ' '))); !errors.Is(err, ErrInvalid) {
		t.Errorf("one extra byte: %v", err)
	}
	if _, err := open(buildZip(t, index("fabric-loader", "1", files...))); !errors.Is(err, ErrInvalid) {
		t.Errorf("one extra file: %v", err)
	}
	entries := func(prefix string, n int) []entry {
		es := make([]entry, n)
		for i := range es {
			es[i] = entry{name: fmt.Sprintf("%s%d", prefix, i)}
		}
		return es
	}
	ix := index("fabric-loader", "1")
	t.Run("override count across both roots", func(t *testing.T) {
		es := append(entries("overrides/o", MaxOverrides/2), entries("server-overrides/s", MaxOverrides/2)...)
		es = append(es, entry{name: "server-overrides/extra"})
		_, err := open(buildZip(t, ix, es...))
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "override entries") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("zip entries", func(t *testing.T) {
		// The index puts us one over the limit. archive/zip already emits a
		// ZIP64 directory for this many entries, so reuse it for both cases.
		data := buildZip(t, ix, slices.Repeat([]entry{{name: "client-overrides/c"}}, 150_000)...)
		if _, err := open(data); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "entries") {
			t.Fatalf("err = %v", err)
		}

		// As in a ZIP over 4 GiB, the size and offset must come from ZIP64.
		const endLength = 22 // EOCD without a comment
		end := data[len(data)-endLength:]
		for i := 12; i < 20; i++ {
			end[i] = 0xff
		}
		if _, err := Open(bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "entries") {
			t.Fatalf("ZIP64 directory: %v", err)
		}
	})
	t.Run("zip directory bytes", func(t *testing.T) {
		// The declared size alone is refused, so no directory is needed.
		end := make([]byte, 22)
		binary.LittleEndian.PutUint32(end, 0x06054b50)
		binary.LittleEndian.PutUint32(end[12:], 32<<20+1)
		_, err := open(end)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "directory") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestCheckPath(t *testing.T) {
	for _, bad := range []string{
		"", "../x", "a/../b", "..", ".", "./a", "/x", `\x`, `a\b`, "C:/x", "a//b", "a/", "a\x00b", "a\x7fb",
		strings.Repeat("a/", MaxPathSegments) + "b", // 33 segments
		strings.Repeat("a", MaxPathBytes+1),
		"a\xffb",
	} {
		if err := CheckPath(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("CheckPath(%q) = %v", bad, err)
		}
	}
	for _, good := range []string{
		"mods/a.jar", "config/x/y z.toml", "a", ".hidden/x", "a..b", "Ünïcode/ß.txt",
		strings.Repeat("a/", MaxPathSegments-1) + "b",
		strings.Repeat("a", MaxPathBytes),
	} {
		if err := CheckPath(good); err != nil {
			t.Errorf("CheckPath(%q) = %v", good, err)
		}
	}
}

func TestLoader(t *testing.T) {
	ix := &Index{Dependencies: map[string]string{"minecraft": "1.21.1", "forge": "52.1.20"}}
	if loader, version, err := ix.Loader(); err != nil || loader != runtimev1.SoftwareForge || version != "52.1.20" {
		t.Fatalf("Forge dependency: %s %q %v", loader, version, err)
	}
	ix = &Index{Dependencies: map[string]string{"minecraft": "1.21.1", "fabric-loader": "1", "neoforge": "2"}}
	if _, _, err := ix.Loader(); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("two loaders: err = %v, want ErrIncompatible", err)
	}
}

func TestOverridesOrder(t *testing.T) {
	p, err := open(buildZip(t, index("neoforge", "21.1.77"),
		entry{name: "server-overrides/config/a.toml", body: "server"},
		entry{name: "overrides/config/a.toml", body: "common"},
		entry{name: "overrides/config/b.toml", body: "common b"},
		entry{name: "client-overrides/config/a.toml", body: "client"},
	))
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	if err := p.Overrides(func(_ string, f *zip.File) error { order = append(order, f.Name); return nil }); err != nil {
		t.Fatal(err)
	}
	if want := []string{"overrides/config/a.toml", "overrides/config/b.toml", "server-overrides/config/a.toml"}; !slices.Equal(order, want) {
		t.Errorf("order = %q, want %q", order, want)
	}
}

func TestReserved(t *testing.T) {
	for _, p := range []string{
		".qumine", ".qumine/addons.json", "cache/x", "logs/latest.log", "libraries/a.jar", "versions/1.21/x.jar",
		"crash-reports/c.txt", "server.properties", "eula.txt", "ops.json", "whitelist.json", "banned-players.json",
		"banned-ips.json", "usercache.json", "world", "world/level.dat", "world/region/r.0.0.mca", "world/datapacks",
		"world/serverconfig",
	} {
		if !Reserved(p) {
			t.Errorf("Reserved(%q) = false", p)
		}
	}
	for _, p := range []string{
		"mods/a.jar", "config/server.properties", "world/datapacks/d.zip", "world/serverconfig/x-server.toml",
		"worldedit/config.yml", "cachedir/x", "server.properties.bak", "kubejs/server_scripts/a.js",
	} {
		if Reserved(p) {
			t.Errorf("Reserved(%q) = true", p)
		}
	}
}

func FuzzOpen(f *testing.F) {
	ix := index("fabric-loader", "0.16.10", file("mods/a.jar"), file("config/b.toml"))
	ixJSON, _ := json.Marshal(ix)
	f.Add(buildZip(f, ix, entry{name: "overrides/config/c.toml", body: "c"}, entry{name: "server-overrides/x"}), false)
	f.Add(buildZip(f, nil, entry{name: IndexName, body: "{}"}), false)
	f.Add([]byte("PK\x05\x06"+strings.Repeat("\x00", 18)), false)
	f.Add(ixJSON, true)
	f.Add([]byte(`{"formatVersion":1,"game":"minecraft","files":[{"path":"a/../b","hashes":{"sha512":"`+hashA+`"},"downloads":["https://x"],"fileSize":1}]}`), true)
	f.Fuzz(func(t *testing.T, data []byte, asIndex bool) {
		if asIndex {
			data = buildZip(t, data, entry{name: "overrides/config/c.toml", body: "c"})
		}
		p, err := open(data)
		if err != nil {
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("error %v does not wrap ErrInvalid", err)
			}
			return
		}
		for _, f := range p.Index().Files {
			if err := CheckPath(f.Path); err != nil {
				t.Fatalf("file path %q: %v", f.Path, err)
			}
		}
		p.Index().ServerFiles([]string{"mods/*"})
		_, _, _ = p.Index().Loader()
		if err := p.Overrides(func(rel string, _ *zip.File) error {
			if err := CheckPath(rel); err != nil {
				t.Fatalf("override path %q: %v", rel, err)
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	})
}
