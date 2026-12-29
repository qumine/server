package world

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/datadir"
)

// CheckPolicy checks the mounted data before startup can clean up a partial
// restore or write any files. Auto leaves bootstrap and upgrade checks alone.
func CheckPolicy(dir string, target runtimev1.SoftwareType, policy runtimev1.WorldPolicy) error {
	if policy == "" || policy == runtimev1.WorldPolicyAuto {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if _, err := root.Lstat(datadir.Restoring); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return err
		}
		return fmt.Errorf("worldPolicy %s: unfinished restore, restore a complete backup before starting", policy)
	}
	want := "world/level.dat"
	if target == runtimev1.SoftwareBedrock {
		want = "worlds/world/level.dat"
	}
	info, err := root.Lstat(want)
	switch {
	case err == nil:
		if !info.Mode().IsRegular() {
			return fmt.Errorf("worldPolicy %s: %s must be a regular file", policy, want)
		}
		if policy == runtimev1.WorldPolicyRequireNew {
			return fmt.Errorf("worldPolicy RequireNew: found %s, use a fresh volume or switch to RequireExisting for a restart", want)
		}
		if info.Size() == 0 {
			return fmt.Errorf("worldPolicy RequireExisting: %s is empty, check the volume mount or restore a backup", want)
		}
		return CheckFormat(root, target)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}

	found, err := misplacedWorld(root)
	if err != nil {
		return err
	}
	if found != "" {
		return fmt.Errorf("worldPolicy %s: found %q instead of %s, check the volume mount and restore layout", policy, found, want)
	}
	if policy == runtimev1.WorldPolicyRequireNew && target != runtimev1.SoftwareBedrock {
		save, _, err := FindSave(dir)
		if err != nil {
			return err
		}
		if save == SaveReadable {
			return fmt.Errorf("worldPolicy RequireNew: found %s_old, a world that the game opens. Use a fresh volume, or restore a backup", want)
		}
	}
	if policy == runtimev1.WorldPolicyRequireExisting {
		return fmt.Errorf("worldPolicy RequireExisting: missing %s, check the volume mount or restore a backup", want)
	}
	return CheckFormat(root, target)
}

// Look only at the volume root and common Java and Bedrock save locations.
// Never normalize a mounted world as we would during archive extraction.
func misplacedWorld(root *os.Root) (string, error) {
	for _, parent := range []string{".", "worlds"} {
		entries, err := fs.ReadDir(root.FS(), parent)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			name := entry.Name()
			if slices.Contains(levelFiles, name) {
				return path.Join(parent, name), nil
			}
			if !entry.IsDir() || notWorld(name) {
				continue
			}
			// A manually unpacked backup may still have its server folder.
			for _, suffix := range []string{"level.dat", "level.dat_old", "world/level.dat", "world/level.dat_old", "worlds/world/level.dat"} {
				file := path.Join(parent, name, suffix)
				if _, err := root.Lstat(file); err == nil {
					return file, nil
				} else if !errors.Is(err, fs.ErrNotExist) {
					return "", err
				}
			}
		}
	}
	return "", nil
}
