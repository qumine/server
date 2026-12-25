package agent

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"syscall"
	"time"
)

type usageCache struct {
	log     *slog.Logger
	mu      sync.Mutex
	bytes   int64
	valid   bool
	next    time.Time
	done    chan struct{}
	stopped bool
	cancel  context.CancelFunc // ends the running scan
	scans   sync.WaitGroup
	skipped bool // an unreadable directory was logged
}

const usageTTL = 5 * time.Minute

// Scrapes trigger the same cached scan as status requests but never wait
// for the first directory walk or publish a guessed zero.
func (u *usageCache) sample(dir string, wait bool) (int64, bool) {
	u.mu.Lock()
	if u.done == nil && !u.stopped && !time.Now().Before(u.next) {
		u.done = make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		u.cancel = cancel
		u.scans.Go(func() {
			defer cancel()
			n, skipped, err := diskUsage(ctx, dir)
			u.mu.Lock()
			defer u.mu.Unlock()
			if skipped != nil && !u.skipped {
				u.skipped = true
				u.log.Warn("disk usage leaves out what the agent cannot read", "err", skipped)
			}
			if err == nil && !u.stopped {
				u.bytes, u.valid = n, true
				u.next = time.Now().Add(usageTTL)
			} else {
				u.next = time.Now().Add(30 * time.Second)
			}
			close(u.done)
			u.done = nil
		})
	}
	done, valid := u.done, u.valid
	u.mu.Unlock()
	if wait && !valid && done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.bytes, u.valid
}

// stop ends a running scan and waits for it; no scan starts after.
func (u *usageCache) stop() {
	u.mu.Lock()
	u.stopped = true
	if u.cancel != nil {
		u.cancel()
	}
	u.mu.Unlock()
	u.scans.Wait()
}

// diskUsage counts allocated blocks, like du, without following links. It
// leaves out what it has no permission to read, such as root's lost+found,
// and returns the first such error as skipped.
func diskUsage(ctx context.Context, dir string) (total int64, skipped, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, nil, err
	}
	defer root.Close()
	type inode struct {
		dev int64
		ino uint64
	}
	seen := make(map[inode]bool)
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var info fs.FileInfo
		if err == nil {
			info, err = d.Info()
		}
		if err != nil {
			// Temporary files can disappear during a live scan.
			if path != "." && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if path != "." && errors.Is(err, fs.ErrPermission) {
				skipped = cmp.Or(skipped, err)
				return nil
			}
			return err
		}
		sys := info.Sys().(*syscall.Stat_t)
		if !info.IsDir() && sys.Nlink > 1 {
			key := inode{int64(sys.Dev), sys.Ino}
			if seen[key] {
				return nil
			}
			seen[key] = true
		}
		total += sys.Blocks * 512
		return nil
	})
	return total, skipped, err
}
