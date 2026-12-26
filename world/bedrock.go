package world

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/qumine/server/datadir"
)

const bedrockWorlds = "worlds"

// isBedrockWorld reports whether dir holds a Bedrock world: its chunks are
// in a LevelDB database, which no Java world has.
func isBedrockWorld(root *os.Root, dir string) bool {
	return exists(root, path.Join(dir, "level.dat")) && exists(root, path.Join(dir, "db", "CURRENT"))
}

// CheckBedrockVersion refuses to open the Bedrock world in dir with a game
// older than the world allows. The game itself opens such a world without a
// warning, and drops what it doesn't know.
func CheckBedrockVersion(dir, game string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	f, _, err := datadir.OpenRegular(root, path.Join(bedrockWorlds, datadir.LevelName, "level.dat"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	// Whether a damaged or very old level.dat opens is for the game to
	// decide, which also keeps a level.dat_old.
	oldest, err := minimumVersion(f)
	if err != nil {
		return nil
	}
	var selected []int32
	for part := range strings.SplitSeq(game, ".") {
		n, err := strconv.ParseInt(part, 10, 32)
		if err != nil {
			return fmt.Errorf("invalid Bedrock version %q", game)
		}
		selected = append(selected, int32(n))
	}
	if slices.Compare(oldest[:3], selected) > 0 {
		return fmt.Errorf("this world needs Bedrock %d.%d.%d or later, and %s is older. Select a newer version, or restore a matching backup before downgrading", oldest[0], oldest[1], oldest[2], game)
	}
	return nil
}

// minimumVersion returns MinimumCompatibleClientVersion of a Bedrock
// level.dat: five numbers, such as 1.26.70.0.0 in a world 1.26.71.1 saved.
func minimumVersion(r io.Reader) (v [5]int32, err error) {
	d := &decoder{r: bufio.NewReader(io.LimitReader(r, maxSize)), order: binary.LittleEndian}
	// The storage version and the length of what follows.
	if err := d.discard(8); err != nil {
		return v, err
	}
	if err := d.root(); err != nil {
		return v, err
	}
	if err := d.find(tagList, "MinimumCompatibleClientVersion", 1); err != nil {
		return v, err
	}
	elem, err := d.r.ReadByte()
	if err != nil {
		return v, unexpected(err)
	}
	if n, err := d.length(); err != nil || elem != tagInt || n != int64(len(v)) {
		return v, errors.New("MinimumCompatibleClientVersion is not five integers")
	}
	for i := range v {
		if v[i], err = d.i32(); err != nil {
			return v, err
		}
	}
	return v, nil
}

// normalizeBedrock moves the active Bedrock world to worlds/world, the only
// one the runtime runs, and returns where it was. found is false when the
// data holds no Bedrock world, or a Java one beside it.
func normalizeBedrock(root *os.Root) (old string, found bool, err error) {
	const want = bedrockWorlds + "/" + datadir.LevelName
	var worlds []string
	for _, parent := range []string{bedrockWorlds, "."} {
		entries, err := fs.ReadDir(root.FS(), parent)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", false, err
		}
		for _, e := range entries {
			dir := path.Join(parent, e.Name())
			switch {
			case !e.IsDir() || notWorld(dir):
			case isBedrockWorld(root, dir):
				worlds = append(worlds, dir)
			case parent == "." && exists(root, path.Join(dir, "level.dat")):
				return "", false, nil
			}
		}
	}
	if len(worlds) == 0 {
		return "", false, nil
	}
	active := worlds[0]
	level, err := bedrockLevelName(root)
	if err != nil {
		return "", false, err
	}
	if named := path.Join(bedrockWorlds, level); level != "" && slices.Contains(worlds, named) {
		active = named
	} else if len(worlds) > 1 && slices.Contains(worlds, want) {
		active = want
	} else if len(worlds) > 1 {
		return "", false, fmt.Errorf("there are several Bedrock worlds (%s) and no level-name in server.properties to tell which one the server ran; keep one of them or set level-name", strings.Join(worlds, ", "))
	}
	if active == want {
		return "", true, nil
	}
	if exists(root, want) {
		return "", false, fmt.Errorf("the active world %q cannot be moved to %q, which exists too; the runtime only runs the latter, so remove or rename one of them", active, want)
	}
	if err := root.MkdirAll(bedrockWorlds, 0o755); err != nil {
		return "", false, err
	}
	if err := root.Rename(active, want); err != nil {
		return "", false, fmt.Errorf("moving world %s to %s: %w", active, want, err)
	}
	return active, true, nil
}

// bedrockLevelName returns level-name from server.properties, which Bedrock
// writes without Java's escapes, or "" when it names no folder in worlds/.
func bedrockLevelName(root *os.Root) (string, error) {
	data, err := datadir.ReadRegular(root, "server.properties", datadir.MaxConfigBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	level := ""
	for line := range strings.Lines(string(data)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "level-name="); ok {
			level = strings.TrimSpace(v)
		}
	}
	if !fs.ValidPath(level) || level == "." || strings.Contains(level, "/") {
		return "", nil
	}
	return level, nil
}
