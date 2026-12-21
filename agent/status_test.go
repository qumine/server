package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/qumine/server/datadir"
)

func TestUsageScan(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "region")
	if err := os.WriteFile(file, make([]byte, 65536), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, file+".link"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, file+".loop"); err != nil {
		t.Fatal(err)
	}
	var want int64
	for _, path := range []string{dir, file, file + ".loop"} {
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		want += fi.Sys().(*syscall.Stat_t).Blocks * 512
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := diskUsage(ctx, dir); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled walk: %v", err)
	}
	var u usageCache
	defer u.stop()
	missing := filepath.Join(dir, "missing")
	if _, _, ok := datadir.Space(missing); ok {
		t.Fatal("reported space for a missing filesystem path")
	}
	if _, ok := u.sample(missing, true); ok {
		t.Fatal("published a failed scan")
	}
	u.next = time.Time{}
	if got, ok := u.sample(dir, true); !ok || got != want {
		t.Fatalf("got %d, valid=%t, want %d allocated bytes", got, ok, want)
	}
	u.next = time.Time{}
	u.sample(missing, false)
	u.scans.Wait()
	if got, ok := u.sample(missing, false); !ok || got != want {
		t.Fatalf("failed refresh replaced %d with %d, valid=%t", want, got, ok)
	}
}

func TestPingFailureWindow(t *testing.T) {
	var s state
	start := time.Now()
	const timeout = time.Minute
	for i := range 5 {
		if s.recordPing(start.Add(time.Duration(i)*timeout), false, timeout) {
			t.Fatal("stopped before first readiness")
		}
	}
	for _, limit := range []time.Duration{timeout, 0, timeout} {
		start = start.Add(10 * timeout)
		s.recordPing(start, true, limit)
		if !s.ready || s.failures != 0 || s.lastPing != start {
			t.Fatal("success did not reset failures")
		}
		for i := 1; i <= 3; i++ {
			if s.recordPing(start.Add(time.Duration(i)*time.Second), false, limit) || s.ready != (i < 3) {
				t.Fatal("incorrect readiness or premature stop", i)
			}
		}
		if s.recordPing(start.Add(2*timeout), false, limit) != (limit > 0) {
			t.Fatal("wrong stop decision", limit)
		}
	}
}
