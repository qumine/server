package sidecar

import (
	"context"
	"syscall"
	"time"

	"github.com/qumine/server/datadir"
)

// The map shares the volume with the world and can outgrow it. On a full
// volume the game can't save, so BlueMap stops drawing while there is still
// room, and starts again only once there is clearly more.
const (
	pausePercent, pauseBytes   = 10, int64(1) << 30
	resumePercent, resumeBytes = 15, int64(3) << 29
	diskInterval               = 15 * time.Second
)

// A disk tells whether the volume has room for drawing.
type disk struct {
	// free reports the volume's free and total bytes and inodes. ok is false
	// when it can't be told, which counts as room.
	free func() (space, inodes usage, ok bool)
	low  bool
}

type usage struct{ free, total int64 }

// under reports whether u has less than percent of its total free. A file
// system that counts no inodes reports a total of 0.
func (u usage) under(percent int64) bool { return u.total > 0 && u.free < u.total/100*percent }

// check reports whether the volume is too full to draw, given what it said
// before.
func (d *disk) check() bool {
	space, inodes, ok := d.free()
	if !ok {
		d.low = false
		return false
	}
	percent, least := int64(pausePercent), pauseBytes
	if d.low {
		percent, least = resumePercent, resumeBytes
	}
	d.low = space.under(percent) || space.free < least || inodes.under(percent)
	return d.low
}

// volume reads the free space and inodes of the file system that holds dir.
func volume(dir string) func() (space, inodes usage, ok bool) {
	return func() (space, inodes usage, ok bool) {
		space.free, space.total, ok = datadir.Space(dir)
		var st syscall.Statfs_t
		if !ok || syscall.Statfs(dir, &st) != nil {
			return usage{}, usage{}, false
		}
		return space, usage{int64(st.Ffree), int64(st.Files)}, true
	}
}

// until runs run until it returns or the volume's state is no longer low.
// changed reports the latter, after which run was told to stop and has.
func (d *disk) until(ctx context.Context, low bool, run func(context.Context) error) (changed bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	tick := time.NewTicker(diskInterval)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return changed, err
		case <-tick.C:
			if !changed && d.check() != low {
				changed = true
				cancel()
			}
		}
	}
}
