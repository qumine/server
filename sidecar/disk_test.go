package sidecar

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const gib = int64(1) << 30

// Drawing stops while the game still has room to save, and starts again only
// with clearly more, so that a volume near the limit doesn't restart BlueMap
// again and again.
func TestDiskLow(t *testing.T) {
	inodes := usage{900, 1000}
	for name, tt := range map[string]struct {
		space, inodes usage
		unknown       bool
		before, want  bool
	}{
		"room":                             {space: usage{10 * gib, 20 * gib}, inodes: inodes},
		"under a tenth":                    {space: usage{2*gib - 1<<28, 20 * gib}, inodes: inodes, want: true},
		"under 1 GiB of a small one":       {space: usage{gib - 1, 4 * gib}, inodes: inodes, want: true},
		"between, drawing":                 {space: usage{5 * gib / 2, 20 * gib}, inodes: inodes},
		"between, paused":                  {space: usage{5 * gib / 2, 20 * gib}, inodes: inodes, before: true, want: true},
		"room again":                       {space: usage{7 * gib / 2, 20 * gib}, inodes: inodes, before: true},
		"a small one between, paused":      {space: usage{5 * gib / 4, 4 * gib}, inodes: inodes, before: true, want: true},
		"no inodes":                        {space: usage{10 * gib, 20 * gib}, inodes: usage{50, 1000}, want: true},
		"a file system that counts none":   {space: usage{10 * gib, 20 * gib}},
		"a file system that tells nothing": {unknown: true, before: true},
	} {
		d := &disk{low: tt.before, free: func() (usage, usage, bool) { return tt.space, tt.inodes, !tt.unknown }}
		if got := d.check(); got != tt.want {
			t.Errorf("%s: low = %v", name, got)
		}
	}
	if space, _, ok := volume(t.TempDir())(); !ok || space.total <= 0 || space.free > space.total {
		t.Errorf("this volume: %+v, %v", space, ok)
	}
}

// BlueMap keeps showing the map while the volume is full, and never two of it
// run at once.
func TestMapStaysWhileTheVolumeIsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var free atomic.Int64
		free.Store(10 * gib)
		d := &disk{free: func() (usage, usage, bool) { return usage{free.Load(), 20 * gib}, usage{}, true }}
		ctx, cancel := context.WithCancel(t.Context())
		crash := make(chan error)
		var modes []bool
		running := 0
		done := make(chan error, 1)
		go func() {
			done <- drawWithin(ctx, d, slog.New(slog.DiscardHandler), func(ctx context.Context, draw bool) error {
				if running++; running != 1 {
					t.Error("two at once")
				}
				defer func() { running-- }()
				modes = append(modes, draw)
				select {
				case <-ctx.Done():
					time.Sleep(time.Second) // It saves first.
					return ctx.Err()
				case err := <-crash:
					return err
				}
			})
		}()
		for _, step := range []struct {
			free int64
			want []bool
		}{{10 * gib, []bool{true}}, {gib / 2, []bool{true, false}}, {gib, []bool{true, false}}, {10 * gib, []bool{true, false, true}}} {
			free.Store(step.free)
			time.Sleep(2 * diskInterval)
			synctest.Wait()
			if !slices.Equal(modes, step.want) {
				t.Fatalf("with %d GiB free, drawing went %v, want %v", step.free/gib, modes, step.want)
			}
		}
		want := errors.New("out of memory")
		crash <- want
		if err := <-done; !errors.Is(err, want) {
			t.Errorf("a crash: %v", err)
		}
		cancel()
	})
}

func TestBlueMapArgsWithoutDrawing(t *testing.T) {
	draws := func(args []string) bool { return slices.Contains(args, "-r") || slices.Contains(args, "-u") }
	if on, off := blueMapArgs("b.jar", "c", "26.4", true), blueMapArgs("b.jar", "c", "26.4", false); !draws(on) || draws(off) || !slices.Contains(off, "-w") {
		t.Errorf("drawing %v, only showing %v", on, off)
	}
}
