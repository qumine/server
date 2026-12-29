package world

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/qumine/server/datadir"
)

// Save is what a Java server finds in world/ when it starts.
type Save int

const (
	// SaveNone is no saved world: the game creates one.
	SaveNone Save = iota
	// SaveReadable is a world that the game opens. It takes level.dat_old if a
	// crash left only that.
	SaveReadable
	// SaveDamaged is a world without either. The game would create a new one in
	// its remains.
	SaveDamaged
)

// besideWorld are the entries of world/ that can be there before a world is:
// datapacks and settings that a pack or an addon brings, and what an owner
// prepares.
func besideWorld(name string) bool {
	switch name {
	case "datapacks", "serverconfig", "session.lock", "paper-world.yml", "resources.zip", "icon.png":
		return true
	}
	return strings.HasPrefix(name, ".")
}

// FindSave decides whether dataDir has a Java world. All that depends on it, such
// as the settings of a new world, has to ask here. trace is a file that a
// damaged world left. What can't be read is an error, never no world.
func FindSave(dataDir string) (save Save, trace string, err error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return SaveNone, "", err
	}
	defer root.Close()
	return findSave(root, datadir.LevelName)
}

// levelFiles are what the game opens a Java world by, the first if it can.
var levelFiles = []string{"level.dat", "level.dat_old"}

// hasLevel reports whether the folder holds a Java world that the game opens.
func hasLevel(root *os.Root, folder string) bool {
	return slices.ContainsFunc(levelFiles, func(name string) bool { return exists(root, path.Join(folder, name)) })
}

// findSave is FindSave for the world in any folder.
func findSave(root *os.Root, level string) (save Save, trace string, err error) {
	for _, name := range levelFiles {
		_, err := root.Lstat(path.Join(level, name))
		if err == nil {
			return SaveReadable, "", nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return SaveNone, "", err
		}
	}
	entries, err := fs.ReadDir(root.FS(), level)
	if errors.Is(err, fs.ErrNotExist) {
		return SaveNone, "", nil
	}
	if err != nil {
		return SaveNone, "", err
	}
	for _, e := range entries {
		if besideWorld(e.Name()) {
			continue
		}
		// Minecraft creates its folders before it saves anything.
		err := fs.WalkDir(root.FS(), path.Join(level, e.Name()), func(name string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			trace = name
			return fs.SkipAll
		})
		if err != nil {
			return SaveNone, "", err
		}
		if trace != "" {
			return SaveDamaged, trace, nil
		}
	}
	return SaveNone, "", nil
}

// DamagedError explains the damaged world in the folder. trace is one of its
// files.
func DamagedError(level, trace string) error {
	return fmt.Errorf("%s/ has saved files such as %s, but no level.dat, so the world can't be opened. Restore a backup, or put level.dat back. For a new world, move everything in %s/ away first", level, trace, level)
}
