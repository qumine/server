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
	"slices"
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
	// maxPlayerSaves bounds how often the world is saved because a player's
	// file is newer than it.
	maxPlayerSaves = 3
	// playerFileGap is how long a player's file may be away. The game
	// replaces it by renaming two others.
	playerFileGap = time.Second
)

// playerTemp is a file the game writes before it takes a player's place.
var playerTemp = regexp.MustCompile(`^[0-9a-f-]{36}-[0-9]+\.dat$`)

// playerFiles reads the players' files that belong to a save. The game goes
// on writing them while saving is off, when a player leaves and every few
// minutes. Archived later, they no longer match the chests in the world, and
// items double or get lost. All methods of a nil one do nothing.
type playerFiles struct {
	dir string
	log *slog.Logger

	frozen   *archive.Frozen
	spool    *fileBuffer
	saves    int
	folders  []string  // those of playerFolders that can be read
	expected []string  // the files before the save
	level    time.Time // when level.dat was written before the save
}

func (p *playerFiles) close() {
	if p.spool != nil {
		p.spool.Release()
	}
}

// expect notes what there is before a save.
func (p *playerFiles) expect() error {
	if p == nil {
		return nil
	}
	p.level, p.expected, p.folders = p.levelTime(), p.expected[:0], playerFolders
	// The archive has a linked world under its real name, where the usual
	// walk finds it.
	if fi, err := os.Lstat(filepath.Join(p.dir, datadir.LevelName)); err != nil || !fi.IsDir() {
		p.folders = nil
	}
	for _, folder := range p.folders {
		err := filepath.WalkDir(filepath.Join(p.dir, folder), func(name string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if ext := path.Ext(d.Name()); d.Type().IsRegular() && (ext == ".dat" || ext == ".json") && !playerTemp.MatchString(d.Name()) {
				p.expected = append(p.expected, filepath.ToSlash(strings.TrimPrefix(name, filepath.Clean(p.dir)+string(filepath.Separator))))
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("reading the players' files: %w", err)
		}
	}
	return nil
}

// read reads the players' files right after a save. again asks for another
// one, because a player's file was written after the save. In a save, the game
// writes level.dat after the players, and nobody leaves before it is done.
func (p *playerFiles) read(ctx context.Context) (again bool, err error) {
	if p == nil {
		return false, nil
	}
	level := p.levelTime()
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
		if p.frozen, err = archive.Freeze(ctx, p.dir, p.folders, p.spool.f); err != nil {
			return false, fmt.Errorf("reading the players' files: %w", err)
		}
		i := slices.IndexFunc(p.expected, func(name string) bool { return !p.frozen.Has(name) })
		if i < 0 {
			break
		}
		if time.Since(start) > playerFileGap {
			return false, fmt.Errorf("the player file %s disappeared during the save", p.expected[i])
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	p.saves++
	// Without a new level.dat there is nothing to compare with.
	late, ok := p.frozen.NewerThan(level)
	if !ok || !level.After(p.level) {
		return false, nil
	}
	if p.saves == maxPlayerSaves {
		p.log.Warn("a player's file is newer than the saved world after every save, so items that player just moved can be in the backup twice or not at all", "path", late, "saves", p.saves)
		return false, nil
	}
	p.log.Info("a player was saved after the world, saving again", "path", late)
	return true, nil
}

func (p *playerFiles) levelTime() time.Time {
	fi, err := os.Lstat(filepath.Join(p.dir, datadir.LevelName, "level.dat"))
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}
