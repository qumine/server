package world

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/props"
)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, body := range files {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// jar returns a zip with the named, empty files.
func jar(names ...string) string {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, n := range names {
		if _, err := zw.Create(n); err != nil {
			panic(err)
		}
	}
	if err := zw.Close(); err != nil {
		panic(err)
	}
	return b.String()
}

var (
	fabricJar = jar("fabric.mod.json")
	neoJar    = jar("META-INF/neoforge.mods.toml")
	multiJar  = jar("fabric.mod.json", "META-INF/neoforge.mods.toml")
	forgeJar  = jar("META-INF/mods.toml")
	bothForge = jar("META-INF/mods.toml", "META-INF/neoforge.mods.toml")
	libJar    = jar("com/example/Lib.class")
)

// manyJars has 32 library jars before a Fabric one.
func manyJars(level string) map[string]string {
	files := map[string]string{"world/level.dat": level, "mods/z.jar": fabricJar}
	for i := range 32 {
		files[fmt.Sprintf("mods/a%02d.jar", i)] = libJar
	}
	return files
}

func TestInspect(t *testing.T) {
	level := string(levelDat(t))
	cases := []struct {
		name     string
		files    map[string]string
		dv       int32
		software string
	}{
		{"empty", nil, 0, ""},
		{"missing level-name folder", map[string]string{"world/level.dat": level, "server.properties": "level-name=survival\n"}, 5023, "Vanilla"},
		{"paper", map[string]string{"world/level.dat": level, "config/paper-global.yml": "_version: 29\n"}, 5023, "Paper"},
		{"staged Bukkit settings in a Vanilla backup", map[string]string{"world/level.dat": level, ".qumine/software.json": `{"type":"Vanilla","version":"1.21.11"}`, "bukkit.yml": "invalid"}, 5023, "Vanilla"},
		{"split dimensions override a Vanilla marker", map[string]string{"world/level.dat": level, ".qumine/software.json": `{"type":"Vanilla"}`, "bukkit.yml": "", "world_nether/DIM-1/r": "nether"}, 5023, "Paper"},
		{"unmarked Bukkit settings", map[string]string{"world/level.dat": level, "bukkit.yml": ""}, 5023, "Paper"},
		{"forge", map[string]string{"world/level.dat": level, "config/forge-common.toml": ""}, 5023, "Forge"},
		{"neoforge", map[string]string{"world/level.dat": level, "config/neoforge-server.toml": ""}, 5023, "NeoForge"},
		{"neoforge for 1.20.1 writes forge's files", map[string]string{"world/level.dat": level, ".qumine/software.json": `{"type":"NeoForge","version":"1.20.1"}`, "config/forge-common.toml": ""}, 5023, "NeoForge"},
		// The agent's marker decides when the loader left no files of its
		// own, as a Fabric 26.x server without remapped jars.
		{"fabric marker", map[string]string{"world/level.dat": level, ".qumine/software.json": `{"type":"Fabric","version":"26.4","loaderVersion":"0.20.1"}`}, 5023, "Fabric"},
		{"marker beats the mods", map[string]string{"world/level.dat": level, ".qumine/software.json": `{"type":"Fabric"}`, "mods/a.jar": neoJar}, 5023, "Fabric"},
		{"loader files beat the marker", map[string]string{"world/level.dat": level, ".qumine/software.json": `{"type":"NeoForge"}`, ".fabric/processedMods/x": ""}, 5023, "Fabric"},
		{"paper marker decides nothing", map[string]string{"world/level.dat": level, ".qumine/software.json": `{"type":"Paper"}`}, 5023, "Vanilla"},
		{"corrupt marker", map[string]string{"world/level.dat": level, ".qumine/software.json": `{"type":`}, 5023, "Vanilla"},
		// Then the jars in mods/.
		{"Fabric mods override a vanilla marker", map[string]string{"world/level.dat": level, ".qumine/software.json": `{"type":"Vanilla"}`, "mods/a.jar": libJar, "mods/b.jar": fabricJar}, 5023, "Fabric"},
		{"neoforge mods", map[string]string{"world/level.dat": level, "mods/a.jar": neoJar}, 5023, "NeoForge"},
		{"mods beat paper", map[string]string{"world/level.dat": level, "config/paper-global.yml": "", "mods/a.jar": fabricJar}, 5023, "Fabric"},
		{"multi-loader mods say nothing", map[string]string{"world/level.dat": level, "mods/a.jar": multiJar}, 5023, "Vanilla"},
		{"mods for both loaders say nothing", map[string]string{"world/level.dat": level, "mods/a.jar": fabricJar, "mods/b.jar": neoJar}, 5023, "Vanilla"},
		{"forge mods may be neoforge's", map[string]string{"world/level.dat": level, "mods/a.jar": forgeJar}, 5023, "Vanilla"},
		{"forge and neoforge mod says nothing", map[string]string{"world/level.dat": level, "mods/a.jar": bothForge}, 5023, "Vanilla"},
		{"neoforge mods beside an old one", map[string]string{"world/level.dat": level, "mods/a.jar": forgeJar, "mods/b.jar": neoJar}, 5023, "NeoForge"},
		{"paper beats forge mods", map[string]string{"world/level.dat": level, "config/paper-global.yml": "", "mods/a.jar": forgeJar}, 5023, "Paper"},
		{"a vanilla marker beats forge mods", map[string]string{"world/level.dat": level, ".qumine/software.json": `{"type":"Vanilla"}`, "mods/a.jar": forgeJar}, 5023, "Vanilla"},
		{"not a jar", map[string]string{"world/level.dat": level, "mods/a.jar": "garbage", "mods/b.jar.disabled": fabricJar}, 5023, "Vanilla"},
		{"only the first 32 jars", manyJars(level), 5023, "Vanilla"},
		{"corrupt level.dat", map[string]string{"world/level.dat": "garbage"}, -1, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, c.files)
			info, err := Inspect(dir)
			if c.dv < 0 {
				if err == nil {
					t.Fatalf("no error, got %+v", info)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if info.DataVersion != c.dv || info.SoftwareType != c.software {
				t.Errorf("got %+v, want %d %q", info, c.dv, c.software)
			}
		})
	}
}

func TestLevelName(t *testing.T) {
	for v, want := range map[string]string{
		"./survival/":       "survival",
		"./worlds/survival": "worlds/survival",
		".":                 "world",
		"../../etc":         "world",
	} {
		if got, _ := levelName(props.Parse([]byte("level-name=" + v + "\n"))); got != want {
			t.Errorf("level-name=%s: %q, want %q", v, got, want)
		}
	}
}

func TestNormalizeLevelName(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"server.properties":       "level-name=survival\nmotd=hi\n",
		"survival/level.dat":      string(levelDat(t)),
		"survival_nether/DIM-1/r": "n",
		"survival_the_end/DIM1/r": "e",
	})
	old, err := NormalizeLevelName(dir)
	if err != nil || old != "survival" {
		t.Fatalf("old = %q, %v", old, err)
	}
	for _, p := range []string{"world/level.dat", "world_nether/DIM-1/r", "world_the_end/DIM1/r"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	data, _ := os.ReadFile(filepath.Join(dir, "server.properties"))
	p := props.Parse(data)
	if v, _ := p.Get("level-name"); v != "world" {
		t.Errorf("level-name = %q", v)
	}
	if v, _ := p.Get("motd"); v != "hi" {
		t.Errorf("motd lost: %q", v)
	}
	if old, err := NormalizeLevelName(dir); err != nil || old != "" {
		t.Errorf("second run: %q %v", old, err)
	}
}

// The active world cannot become "world" when that, or one of its
// dimension folders, exists, and the agent's state or lost+found is no
// world: nothing moves and the caller fails.
func TestNormalizeLevelNameConflict(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"server.properties": {"server.properties": "level-name=other\n#" + strings.Repeat("x", 4<<20), "other/level.dat": "x", "world/level.dat": "y"},
		"world":             {"other/level.dat": "x", "world/level.dat": "y"},
		"world_nether":      {"other/level.dat": "x", "other_nether/DIM-1/r": "n", "world_nether/DIM-1/r": "m"},
		".qumine":           {"server.properties": "level-name=.qumine\n", ".qumine/level.dat": "x", ".qumine/restoring": ""},
		"lost+found":        {"server.properties": "level-name=lost+found\n", "lost+found/level.dat": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if _, ok := files["server.properties"]; !ok {
				files["server.properties"] = "level-name=other\n"
			}
			write(t, dir, files)
			if _, err := NormalizeLevelName(dir); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("err = %v", err)
			}
			for p := range files {
				if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
					t.Errorf("moved: %v", err)
				}
			}
		})
	}
}

// Without a level-name, a world in another folder is the one to run when
// it is the only one: an export of a server folder can lack
// server.properties. Bukkit's dimension folders have a level.dat too.
func TestNormalizeLevelNameWithoutLevelName(t *testing.T) {
	level := string(levelDat(t))
	for _, c := range []struct {
		name  string
		files map[string]string
		old   string   // moved to world/, with
		moved []string // these
		err   string
	}{
		{"one world", map[string]string{"survival/level.dat": level, "survival_nether/level.dat": level, "survival_nether/DIM-1/r": "n", "survival_the_end/level.dat": level},
			"survival", []string{"world_nether/DIM-1/r", "world_the_end/level.dat"}, ""},
		{"world exists", map[string]string{"world/level.dat": level, "other/level.dat": level}, "", nil, ""},
		{"agent state and lost+found", map[string]string{".qumine/level.dat": level, "lost+found/level.dat": level, "survival/level.dat": level}, "survival", nil, ""},
		{"two worlds", map[string]string{"a/level.dat": level, "b/level.dat": level}, "", nil, "(a, b)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, c.files)
			old, err := NormalizeLevelName(dir)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, "a/level.dat")); err != nil {
					t.Errorf("moved: %v", err)
				}
				return
			}
			if err != nil || old != c.old {
				t.Fatalf("old = %q, %v", old, err)
			}
			if info, err := Inspect(dir); err != nil || info.DataVersion != 5023 {
				t.Errorf("inspect = %+v, %v", info, err)
			}
			for _, p := range c.moved {
				if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
					t.Errorf("%s: %v", p, err)
				}
			}
		})
	}
}

func TestUpgradeProtectsExistingWorld(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"world/level.dat": string(levelDat(t)), ".qumine/software.json": `{"type":"Quilt"}`})
	if _, err := CheckUpgrade(dir, runtimev1.SoftwareQuilt, 5023); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckUpgrade(dir, runtimev1.SoftwareQuilt, 4189); err == nil {
		t.Fatal("accepted a data version downgrade")
	}
	if _, err := CheckUpgrade(dir, runtimev1.SoftwareFabric, 5023); err == nil {
		t.Fatal("silently changed mod loaders on an existing world")
	}
}

// NeoForge for 1.20.2 to 1.20.4 used Forge's mods.toml, so mods alone cannot
// tell a world of one from the other's. Files Forge wrote can.
func TestUpgradeOfForgeMods(t *testing.T) {
	level := string(levelDat(t))
	for _, c := range []struct {
		name  string
		files map[string]string
		open  []runtimev1.SoftwareType
	}{
		{"mods.toml alone", map[string]string{"world/level.dat": level, "mods/a.jar": forgeJar}, []runtimev1.SoftwareType{runtimev1.SoftwareForge, runtimev1.SoftwareNeoForge}},
		{"forge config", map[string]string{"world/level.dat": level, "mods/a.jar": forgeJar, "config/forge-common.toml": ""}, []runtimev1.SoftwareType{runtimev1.SoftwareForge}},
		{"vanilla marker", map[string]string{"world/level.dat": level, "mods/a.jar": forgeJar, ".qumine/software.json": `{"type":"Vanilla"}`}, []runtimev1.SoftwareType{runtimev1.SoftwareForge, runtimev1.SoftwareNeoForge, runtimev1.SoftwarePaper, runtimev1.SoftwareFabric}},
		{"forge marker", map[string]string{"world/level.dat": level, "mods/a.jar": forgeJar, ".qumine/software.json": `{"type":"Forge"}`}, []runtimev1.SoftwareType{runtimev1.SoftwareForge}},
	} {
		dir := t.TempDir()
		write(t, dir, c.files)
		for _, sw := range []runtimev1.SoftwareType{runtimev1.SoftwareForge, runtimev1.SoftwareNeoForge, runtimev1.SoftwarePaper, runtimev1.SoftwareFabric} {
			if _, err := CheckUpgrade(dir, sw, 0); (err == nil) != slices.Contains(c.open, sw) {
				t.Errorf("%s: opening with %s: %v", c.name, sw, err)
			}
		}
	}
}

func TestWorldFormatBoundary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   map[string]string
		allowed runtimev1.SoftwareType
	}{
		{"Java", map[string]string{"world/level.dat": string(levelDat(t)), "pumpkin.toml": "unused", ".qumine/software.json": `{"type":"Vanilla"}`}, runtimev1.SoftwareVanilla},
		{"Pumpkin", map[string]string{"world/level.dat": "native", ".qumine/software.json": `{"type":"Pumpkin"}`}, runtimev1.SoftwarePumpkin},
		{"Bedrock", map[string]string{"worlds/world/level.dat": "native"}, runtimev1.SoftwareBedrock},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, tc.files)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			info, err := Inspect(dir)
			if err != nil || info.SoftwareType != string(tc.allowed) {
				t.Fatalf("Inspect = %+v, %v", info, err)
			}
			for _, sw := range []runtimev1.SoftwareType{runtimev1.SoftwareVanilla, runtimev1.SoftwarePumpkin, runtimev1.SoftwareBedrock} {
				if err := CheckPolicy(dir, sw, runtimev1.WorldPolicyRequireExisting); (err == nil) != (sw == tc.allowed) {
					t.Errorf("RequireExisting with %s: %v", sw, err)
				}
				if err := CheckPolicy(dir, sw, runtimev1.WorldPolicyRequireNew); err == nil {
					t.Errorf("RequireNew accepted saved world for %s", sw)
				}
				if err := CheckFormat(root, sw); (err == nil) != (sw == tc.allowed) {
					t.Errorf("opening with %s: %v", sw, err)
				}
			}
			level := "world/level.dat"
			if tc.allowed == runtimev1.SoftwareBedrock {
				level = "worlds/world/level.dat"
			}
			write(t, dir, map[string]string{level: ""})
			if err := CheckPolicy(dir, tc.allowed, runtimev1.WorldPolicyRequireExisting); err == nil || !strings.Contains(err.Error(), level) {
				t.Errorf("RequireExisting with empty %s: %v", level, err)
			}
			if err := CheckPolicy(dir, tc.allowed, runtimev1.WorldPolicyAuto); err != nil {
				t.Errorf("Auto with empty %s: %v", level, err)
			}
		})
	}
}

func TestMisplacedWorld(t *testing.T) {
	for _, file := range []string{"level.dat", "survival/level.dat", "MyServer/world/level.dat", "worlds/Bedrock level/level.dat"} {
		dir := t.TempDir()
		write(t, dir, map[string]string{file: "saved"})
		for _, policy := range []runtimev1.WorldPolicy{runtimev1.WorldPolicyRequireNew, runtimev1.WorldPolicyRequireExisting} {
			if err := CheckPolicy(dir, runtimev1.SoftwarePaper, policy); err == nil || !strings.Contains(err.Error(), file) || !strings.Contains(err.Error(), "world/level.dat") {
				t.Errorf("%s, %s: %v", file, policy, err)
			}
		}
		if err := CheckPolicy(dir, runtimev1.SoftwarePaper, runtimev1.WorldPolicyAuto); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(filepath.Join(dir, file)); err != nil || string(b) != "saved" {
			t.Fatalf("misplaced world changed: %q %v", b, err)
		}
	}
}
