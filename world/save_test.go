package world

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

func TestFindSave(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		want  Save
		trace string
	}{
		{"nothing", nil, SaveNone, ""},
		{"another folder", []string{"world_nether/DIM-1/region/r.0.0.mca", "mods/a.jar"}, SaveNone, ""},
		{"what a pack brings", []string{"world/datapacks/a.zip", "world/serverconfig/forge-server.toml", "world/session.lock", "world/paper-world.yml"}, SaveNone, ""},
		{"empty folders of a first start", []string{"world/session.lock", "world/playerdata/", "world/data/", "world/DIM-1/region/"}, SaveNone, ""},
		{"a world", []string{"world/level.dat", "world/region/r.0.0.mca"}, SaveReadable, ""},
		{"a crash while saving", []string{"world/level.dat_old", "world/region/r.0.0.mca"}, SaveReadable, ""},
		{"only regions", []string{"world/region/r.0.0.mca"}, SaveDamaged, "world/region/r.0.0.mca"},
		{"only players", []string{"world/datapacks/a.zip", "world/playerdata/x.dat"}, SaveDamaged, "world/playerdata/x.dat"},
		{"only a dimension", []string{"world/DIM7/region/r.0.0.mca"}, SaveDamaged, "world/DIM7/region/r.0.0.mca"},
		{"only a mod's data", []string{"world/data/idcounts.dat"}, SaveDamaged, "world/data/idcounts.dat"},
		{"only a new layout", []string{"world/dimensions/minecraft/overworld/region/r.0.0.mca"}, SaveDamaged, "world/dimensions/minecraft/overworld/region/r.0.0.mca"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range tc.files {
				path := filepath.Join(dir, name)
				folder := name[len(name)-1] == '/'
				if folder {
					path = filepath.Join(path, "x")
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if !folder {
					if err := os.WriteFile(path, nil, 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			save, trace, err := FindSave(dir)
			if err != nil || save != tc.want || trace != tc.trace {
				t.Errorf("got %d %q, %v", save, trace, err)
			}
		})
	}
	// What can't be read is no reason to create a world.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "world"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := FindSave(dir); err == nil {
		t.Error("a file named world counts as no world")
	}
}

// Where only level.dat_old is left, a new world is not what the game opens.
func TestPolicyWithOldLevel(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"world/level.dat_old": string(levelDat(t))})
	for _, sw := range []runtimev1.SoftwareType{runtimev1.SoftwareForge, runtimev1.SoftwarePumpkin} {
		if err := CheckPolicy(dir, sw, runtimev1.WorldPolicyRequireNew); err == nil || !strings.Contains(err.Error(), "world/level.dat_old") {
			t.Errorf("RequireNew with %s: %v", sw, err)
		}
	}
	// RequireExisting asks for a complete world.
	if err := CheckPolicy(dir, runtimev1.SoftwareForge, runtimev1.WorldPolicyRequireExisting); err == nil {
		t.Error("RequireExisting accepted a world without level.dat")
	}
	for _, sw := range []runtimev1.SoftwareType{runtimev1.SoftwarePumpkin, runtimev1.SoftwareBedrock} {
		if _, err := CheckUpgrade(dir, sw, 0); err == nil {
			t.Errorf("%s may open a Java world", sw)
		}
	}
	// A first start that died may go on: checkSave in the agent decides.
	remains := t.TempDir()
	write(t, remains, map[string]string{"world/region/r.0.0.mca": ""})
	if err := CheckPolicy(remains, runtimev1.SoftwareForge, runtimev1.WorldPolicyRequireNew); err != nil {
		t.Errorf("RequireNew in the remains of a first start: %v", err)
	}
}

// A world with its own folder name is found there, too, and never passed over
// for a new one.
func TestNormalizeOldLevel(t *testing.T) {
	level := string(levelDat(t))
	for _, tc := range []struct {
		name       string
		properties string
		files      map[string]string
		old, err   string
	}{
		{"named", "level-name=survival\n", map[string]string{"survival/level.dat_old": level, "survival/region/r.0.0.mca": ""}, "survival", ""},
		{"not named", "", map[string]string{"survival/level.dat_old": level, "survival/region/r.0.0.mca": ""}, "survival", ""},
		{"beside a complete one", "", map[string]string{"a/level.dat": level, "b/level.dat_old": level}, "a", ""},
		{"named beside a complete one", "level-name=b\n", map[string]string{"a/level.dat": level, "b/level.dat_old": level}, "", "rename it to level.dat"},
		{"where the server looks, beside a complete one", "level-name=world\n", map[string]string{"a/level.dat": level, "world/level.dat_old": level}, "", ""},
		{"named, and missing", "level-name=c\n", map[string]string{"a/level.dat": level}, "", "(a)"},
		{"one of two", "", map[string]string{"a/level.dat_old": level, "b/level.dat_old": level}, "", "(a, b)"},
		{"remains beside a complete one", "level-name=survival\n", map[string]string{"survival/region/r.0.0.mca": "", "world/level.dat": level}, "", ""},
		{"beside server.properties", "motd=x\n", map[string]string{"level.dat_old": level, "region/r.0.0.mca": ""}, "", "folder named"},
		{"in a subfolder", "level-name=worlds/survival\n", map[string]string{"worlds/survival/level.dat_old": level}, "", "subfolder"},
		{"only remains", "level-name=survival\n", map[string]string{"survival/region/r.0.0.mca": ""}, "", "survival/region/r.0.0.mca"},
		{"only datapacks", "level-name=survival\n", map[string]string{"survival/datapacks/a.zip": ""}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, tc.files)
			if tc.properties != "" {
				write(t, dir, map[string]string{"server.properties": tc.properties})
			}
			old, err := NormalizeLevelName(dir)
			if old != tc.old || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("got %q, %v", old, err)
			}
			if tc.old == "" {
				return
			}
			if save, _, err := FindSave(dir); err != nil || save != SaveReadable {
				t.Errorf("the world is not found: %d, %v", save, err)
			}
		})
	}
}

func TestMisplacedOldLevel(t *testing.T) {
	for _, file := range []string{"level.dat_old", "survival/level.dat_old", "MyServer/world/level.dat_old"} {
		dir := t.TempDir()
		write(t, dir, map[string]string{file: "saved"})
		for _, policy := range []runtimev1.WorldPolicy{runtimev1.WorldPolicyRequireNew, runtimev1.WorldPolicyRequireExisting} {
			if err := CheckPolicy(dir, runtimev1.SoftwarePaper, policy); err == nil || !strings.Contains(err.Error(), file) {
				t.Errorf("%s, %s: %v", file, policy, err)
			}
		}
	}
}
