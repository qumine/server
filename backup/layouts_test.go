package backup

import (
	"archive/zip"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/qumine/server/archive"
	"github.com/qumine/server/world"
)

// restoreLayout does what a restore does with an archive of these files, and
// returns those it leaves, by name.
func restoreLayout(t *testing.T, files map[string]string) (map[string]string, error) {
	tmp, err := os.MkdirTemp(t.TempDir(), "")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	f, err := os.Create(filepath.Join(tmp, "a.zip"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	z := zip.NewWriter(f)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		w, err := z.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write([]byte(files[name])); err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	dir := filepath.Join(tmp, "data")
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, err
	}
	if _, err := archive.Extract(t.Context(), f, dir, archive.Options{MaxBytes: 1 << 20}); err != nil {
		return nil, err
	}
	if _, err := world.NormalizeLevelName(dir); err != nil {
		return nil, err
	}
	out := map[string]string{}
	err = filepath.WalkDir(dir, func(name string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := os.ReadFile(name)
		rel, _ := filepath.Rel(dir, name)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	})
	return out, err
}

// layouts are archives of every combination of worlds, complete, with only
// level.dat_old, with only remains or missing, at the top and in folders, with
// and without a level-name, a folder around it all, and other software's files.
// old is the name of level.dat_old in them. Three things at once find what all
// of them do, in a tenth of the time. QUMINE_LAYOUTS=all takes them all.
func layouts(old string, visit func(name string, files map[string]string)) {
	states := []string{"", "complete", "old", "both", "remains"}
	put := func(files map[string]string, folder, state string) {
		if state == "" {
			return
		}
		files[folder+"region/r.0.0.mca"] = "terrain of " + folder
		if state == "complete" || state == "both" {
			files[folder+"level.dat"] = "complete " + folder
		}
		if state == "old" || state == "both" {
			files[folder+old] = "old " + folder
		}
	}
	for _, around := range []string{"", "MyServer/"} {
		for _, properties := range []string{"", "motd=x", "level-name=world", "level-name=survival"} {
			for _, extra := range []string{"", "nether", "bedrock", "bedrock named", "pumpkin"} {
				for _, top := range states {
					for _, main := range states {
						for _, named := range states {
							for _, other := range []string{"", "complete", "old"} {
								set := 0
								for _, s := range []string{around, properties, extra, top, main, named, other} {
									if s != "" {
										set++
									}
								}
								if set > 3 && os.Getenv("QUMINE_LAYOUTS") != "all" {
									continue
								}
								files := map[string]string{}
								put(files, "", top)
								put(files, "world/", main)
								put(files, "survival/", named)
								put(files, "other/", other)
								if properties != "" {
									files["server.properties"] = properties + "\n"
								}
								switch extra {
								case "nether":
									files["survival_nether/level.dat"], files["survival_nether/DIM-1/region/r.0.0.mca"] = "nether", "nether"
								case "bedrock":
									files["worlds/world/level.dat"], files["worlds/world/db/CURRENT"] = "bedrock", "bedrock"
								case "bedrock named":
									files["worlds/My World/level.dat"], files["worlds/My World/db/CURRENT"] = "bedrock", "bedrock"
								case "pumpkin":
									files["pumpkin.toml"], files["data/ops.json"] = "x", "[]"
								}
								if len(files) == 0 {
									continue
								}
								wrapped := map[string]string{}
								for name, body := range files {
									wrapped[around+name] = body
								}
								visit(fmt.Sprintf("around=%q %q extra=%q top=%q world=%q survival=%q other=%q", around, properties, extra, top, main, named, other), wrapped)
							}
						}
					}
				}
			}
		}
	}
}

// active is the level file and the terrain of the world that the server runs.
func active(files map[string]string) (level, terrain string) {
	for _, name := range []string{"worlds/world/level.dat", "world/level.dat", "world/level.dat_old"} {
		if level, ok := files[name]; ok {
			return level, files["world/region/r.0.0.mca"]
		}
	}
	return "", files["world/region/r.0.0.mca"]
}

// restoreAll restores all layouts, by name. A refused one has no files.
func restoreAll(t *testing.T, old string) map[string]map[string]string {
	t.Helper()
	type layout struct {
		name  string
		files map[string]string
	}
	todo := make(chan layout)
	out := map[string]map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for l := range todo {
				files, err := restoreLayout(t, l.files)
				if err == nil && files == nil {
					files = map[string]string{}
				}
				mu.Lock()
				out[l.name] = files
				mu.Unlock()
			}
		})
	}
	layouts(old, func(name string, files map[string]string) { todo <- layout{name, files} })
	close(todo)
	wg.Wait()
	return out
}

// A complete world always wins: level.dat_old, as any other file of an archive,
// must not change where one is restored to. Without a complete one, it either
// is the server's world or the archive is refused, but never passed over for a
// new world.
func TestRestoreLayouts(t *testing.T) {
	const neutral = "level.bak"
	plain, all := restoreAll(t, neutral), restoreAll(t, "level.dat_old")
	restored, old, refused := 0, 0, 0
	layouts("level.dat_old", func(name string, files map[string]string) {
		out := all[name]
		if level, _ := active(plain[name]); level != "" {
			restored++
			want := map[string]string{}
			for name, body := range plain[name] {
				want[strings.ReplaceAll(name, neutral, "level.dat_old")] = body
			}
			if !maps.Equal(out, want) {
				t.Errorf("%s: a complete world isn't restored as before: got %q, want %q", name, slices.Sorted(maps.Keys(out)), slices.Sorted(maps.Keys(want)))
			}
			return
		}
		if out == nil {
			refused++
			return
		}
		level, terrain := active(out)
		switch {
		case strings.HasPrefix(level, "old "):
			old++
			if want := "terrain of " + strings.TrimPrefix(level, "old "); terrain != want {
				t.Errorf("%s: %q with %q", name, level, terrain)
			}
		case level != "":
			t.Errorf("%s: runs %q, which was not restored without level.dat_old", name, level)
		case terrain == "":
			for file := range files {
				if strings.Contains(file, "level.dat") && !strings.Contains(file, "_nether") {
					t.Errorf("%s: a new world would start beside %s", name, file)
					break
				}
			}
		}
	})
	t.Logf("%d complete worlds, %d from level.dat_old, %d refused", restored, old, refused)
	if restored < 100 || old < 100 {
		t.Error("the table no longer covers both kinds")
	}
}
