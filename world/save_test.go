package world

import (
	"os"
	"path/filepath"
	"testing"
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
