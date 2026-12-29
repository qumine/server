package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/qumine/server/archive"
	"github.com/qumine/server/datadir"
)

// playerFolders hold a file per player: players up to 1.7.5 and from 26.1,
// where it has folders for all three kinds, the others in between. Mods add
// files of their own to them.
var playerFolders = []string{
	datadir.LevelName + "/players",
	datadir.LevelName + "/playerdata",
	datadir.LevelName + "/advancements",
	datadir.LevelName + "/stats",
}

const (
	// maxPlayerSaves and playerSaveLimit bound how often the world is saved
	// because somebody left right after the save.
	maxPlayerSaves  = 10
	playerSaveLimit = 2 * time.Minute
	// playerFileGap is how long a player's file may be away. The game
	// replaces it by renaming two others.
	playerFileGap = time.Second
	// playerSpace stays free for the game beside the copy and an upload part.
	playerSpace = 64 << 20
)

// playerTemp is a file the game writes before it takes a player's place.
var playerTemp = regexp.MustCompile(`^[0-9a-f-]{36}-[0-9]+\.dat$`)

// playerFiles reads the players' files that belong to a save. The game goes
// on writing them while saving is off, when a player leaves and every few
// minutes. Archived later, they no longer match the chests in the world, and
// items double or get lost. All methods of a nil one do nothing.
type playerFiles struct {
	dir   string
	log   *slog.Logger
	part  int64                                       // what an upload part takes of the volume
	space func(dir string) (available int64, ok bool) // for tests; nil is datadir.Space

	frozen *archive.Frozen
	spool  *fileBuffer
	saves  int
	since  time.Time // the first save
	// What there was right before a save.
	paths  []string // where the players' files really are
	before map[string]archive.Version
	level  archive.Version
}

func (p *playerFiles) close() {
	if p.spool != nil {
		p.spool.Release()
	}
}

// expect notes what there is before a save, and that there is space to copy it.
func (p *playerFiles) expect(ctx context.Context) error {
	if p == nil {
		return nil
	}
	if p.since.IsZero() {
		p.since = time.Now()
	}
	if p.spool != nil { // the copy from the last attempt takes space too
		if err := p.spool.Reset(); err != nil {
			return err
		}
	}
	p.level = archive.Version{}
	if fi, err := p.levelInfo(); err == nil {
		p.level = archive.VersionOf(fi)
	}
	size, err := p.list(ctx)
	if err != nil {
		return fmt.Errorf("listing the players' files: %w", err)
	}
	space := p.space
	if space == nil {
		space = func(dir string) (int64, bool) {
			available, _, ok := datadir.Space(dir)
			return available, ok
		}
	}
	if need := size + p.part + playerSpace; size > 0 {
		if available, ok := space(p.dir); ok && available < need {
			return fmt.Errorf("the backup needs %d MiB of free space for a copy of the players' files and an upload part, and there are %d MiB", need>>20+1, available>>20)
		}
	}
	return nil
}

// list finds the players' files, also behind links to other places in the
// data directory, and returns their size.
func (p *playerFiles) list(ctx context.Context) (size int64, err error) {
	base, err := filepath.EvalSymlinks(p.dir)
	if err != nil {
		return 0, err
	}
	world, err := filepath.EvalSymlinks(filepath.Join(base, datadir.LevelName))
	if err != nil {
		return 0, err
	}
	var paths []string
	p.before = map[string]archive.Version{}
	queue := make([]string, 0, len(playerFolders))
	for _, folder := range playerFolders {
		queue = append(queue, filepath.Join(world, strings.TrimPrefix(folder, datadir.LevelName+"/")))
	}
	for ; len(queue) > 0; queue = queue[1:] {
		start := queue[0]
		if target, err := filepath.EvalSymlinks(start); err == nil {
			start = target
		} else if _, lerr := os.Lstat(start); lerr == nil || !errors.Is(err, fs.ErrNotExist) {
			continue // a link to nowhere: the usual walk archives it
		}
		name, err := filepath.Rel(base, start)
		// Never the world itself, or something around it.
		if err != nil || !filepath.IsLocal(name) || within(world, start) || inAny(paths, filepath.ToSlash(name)) {
			continue
		}
		paths = append(paths, filepath.ToSlash(name))
		err = filepath.WalkDir(start, func(file string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if d.Type()&fs.ModeSymlink != 0 {
				queue = append(queue, file)
			}
			if !d.Type().IsRegular() {
				return nil
			}
			fi, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			name, err := filepath.Rel(base, file)
			if err != nil {
				return err
			}
			p.before[filepath.ToSlash(name)] = archive.VersionOf(fi)
			size += fi.Size()
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	// A link can lead to a folder around one that was found before it.
	p.paths = p.paths[:0]
	for i, name := range paths {
		if !inAny(append(paths[:i:i], paths[i+1:]...), name) {
			p.paths = append(p.paths, name)
		}
	}
	return size, nil
}

// within reports whether path is dir or in it.
func within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

func inAny(dirs []string, name string) bool {
	for _, dir := range dirs {
		if name == dir || strings.HasPrefix(name, dir+"/") {
			return true
		}
	}
	return false
}

// read reads the players' files right after a save. again asks for another
// one, because somebody left, or was saved, between the two.
func (p *playerFiles) read(ctx context.Context) (again bool, err error) {
	if p == nil {
		return false, nil
	}
	p.saves++
	level, levelErr := p.levelInfo()
	if p.spool == nil {
		if err := datadir.CheckStateDir(p.dir); err != nil {
			return false, err
		}
		if p.spool, err = newFileBuffer(datadir.TmpDir(p.dir)); err != nil {
			return false, err
		}
	}
	for start := time.Now(); ; {
		if err := p.spool.Reset(); err != nil {
			return false, err
		}
		if p.frozen, err = archive.Freeze(ctx, p.dir, p.paths, p.spool.f); err != nil {
			return false, fmt.Errorf("reading the players' files: %w", err)
		}
		name := p.missing()
		if name == "" {
			break
		}
		if time.Since(start) > playerFileGap {
			return false, fmt.Errorf("the player file %s disappeared during the save", name)
		}
		if err := sleep(ctx, 50*time.Millisecond); err != nil {
			return false, err
		}
	}
	reason := errPlayersLeft
	var late string
	switch {
	case !p.any():
		return false, nil
	case levelErr != nil || archive.VersionOf(level) == p.level:
		reason, late = errNoLevel, datadir.LevelName+"/level.dat"
	default:
		if late = p.late(level.ModTime()); late == "" {
			return false, nil
		}
	}
	if p.saves == maxPlayerSaves || time.Since(p.since) > playerSaveLimit {
		return false, fmt.Errorf("%w (%d saves, last because of %s)", reason, p.saves, late)
	}
	p.log.Info("the players' files don't belong to the save, saving again", "path", late, "saves", p.saves)
	return true, sleep(ctx, min(100*time.Millisecond<<(p.saves-1), 5*time.Second))
}

var (
	errPlayersLeft = errors.New("somebody left the game, or was saved by it, at the very moment of every save, so inventories would not match the world: try the backup again")
	errNoLevel     = errors.New("the server confirmed the save but did not write world/level.dat, so the save may be incomplete: check the server's log and the free space")
)

func (p *playerFiles) any() bool {
	for range p.frozen.Files() {
		return true
	}
	return false
}

// missing returns a player's file that isn't there, although it was before
// the save or its previous version is.
func (p *playerFiles) missing() string {
	for name := range p.before {
		if ext := path.Ext(name); ext != ".dat" && ext != ".json" || playerTemp.MatchString(path.Base(name)) {
			continue
		}
		if _, ok := p.frozen.Version(name); !ok {
			return name
		}
	}
	for old := range p.frozen.Files() {
		name, ok := strings.CutSuffix(old, "_old")
		if !ok || path.Ext(name) != ".dat" {
			continue
		}
		_, there := p.frozen.Version(name)
		if _, leftover := p.before[old]; !there && !leftover {
			return name
		}
	}
	return ""
}

// late returns a player's file that was written after the save, if there is
// one. Two signs show it:
//
//   - It is newer than level.dat. In a save, the game writes that after the
//     players, and nobody leaves before the save is done. File times are only
//     as fine as the kernel's clock tick, so the same time proves nothing.
//   - It was replaced twice since right before the save. From 1.16, the game
//     keeps the version before the last as .dat_old. The save writes everyone
//     online once.
func (p *playerFiles) late(level time.Time) string {
	for name, written := range p.frozen.Files() {
		if written.After(level) {
			return name
		}
		old, ok := p.frozen.Version(name + "_old")
		if !ok || path.Ext(name) != ".dat" || old == p.before[name+"_old"] || old == p.before[name] {
			continue
		}
		// It was replaced once more after it was read.
		if v, _ := p.frozen.Version(name); v == old {
			continue
		}
		return name
	}
	return ""
}

func (p *playerFiles) levelInfo() (fs.FileInfo, error) {
	return os.Stat(filepath.Join(p.dir, datadir.LevelName, "level.dat"))
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
