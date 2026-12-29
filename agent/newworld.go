package agent

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"path"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/world"
)

// newWorldState is there from the first launch without a world until that world
// is saved. Old games write level.dat only with the first save, so a server that
// dies before leaves the same traces as a damaged world, and may go on.
const newWorldState = "new-world.json"

type newWorldMarker struct {
	StartedAt time.Time `json:"startedAt,omitzero"`
}

// checkSave reports whether the server is about to create its world. It refuses
// to do so in the remains of another, and changes nothing itself.
func checkSave(d *datadir.Dir, ri *config.RuntimeInfo) (creates bool, err error) {
	if ri.Type.Native() {
		return false, nil
	}
	save, trace, err := world.FindSave(d.Path)
	if err != nil {
		return false, fail(agentv1.ReasonPrepareFailed, err)
	}
	switch save {
	case world.SaveNone:
		return true, nil
	case world.SaveReadable:
		return false, nil
	}
	var m newWorldMarker
	if err := d.LoadState(newWorldState, &m); err != nil {
		return false, fail(agentv1.ReasonPrepareFailed, err)
	}
	if m.StartedAt.IsZero() {
		return false, fail(agentv1.ReasonInvalidConfig, world.DamagedError(datadir.LevelName, trace))
	}
	return true, nil
}

func noteNewWorld(d *datadir.Dir) error {
	return d.Update(func() error { return d.SaveState(newWorldState, newWorldMarker{StartedAt: time.Now().UTC()}) })
}

func forgetNewWorld(d *datadir.Dir) error {
	return d.Update(func() error {
		err := d.Root().Remove(path.Join(datadir.StateDir, newWorldState))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
}

// watchNewWorld forgets that the world is new as soon as it is saved. From then
// on, its remains are a damaged world.
func watchNewWorld(ctx context.Context, d *datadir.Dir, log *slog.Logger) {
	saved := func() bool {
		save, _, err := world.FindSave(d.Path)
		if err != nil || save != world.SaveReadable {
			return false
		}
		if err := forgetNewWorld(d); err != nil {
			log.Warn("could not record that the new world is saved, trying again", "err", err)
			return false
		}
		return true
	}
	for tick := time.NewTicker(2 * time.Second); ; {
		if saved() {
			tick.Stop()
			return
		}
		select {
		case <-ctx.Done():
			tick.Stop()
			saved() // the last save comes when the server stops
			return
		case <-tick.C:
		}
	}
}
