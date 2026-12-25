package agent

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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
	if _, _, err := diskUsage(ctx, dir); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled walk: %v", err)
	}
	u := usageCache{log: slog.New(slog.DiscardHandler)}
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

// A disk mounted without fsGroup has a lost+found that only root can read.
func TestUsageSkipsUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read every directory")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "region"), make([]byte, 65536), 0600); err != nil {
		t.Fatal(err)
	}
	lost := filepath.Join(dir, "lost+found")
	if err := os.Mkdir(lost, 0); err != nil {
		t.Fatal(err)
	}
	var logs output
	u := usageCache{log: slog.New(slog.NewTextHandler(&logs, nil))}
	defer u.stop()
	for range 2 {
		u.next = time.Time{}
		if got, ok := u.sample(dir, true); !ok || got < 65536 {
			t.Fatalf("got %d, valid=%t beside an unreadable directory", got, ok)
		}
		u.scans.Wait()
	}
	if s := logs.String(); strings.Count(s, "\n") != 1 || !strings.Contains(s, "lost+found") {
		t.Errorf("want one line about lost+found, got %q", s)
	}
	if _, _, err := diskUsage(t.Context(), lost); err == nil {
		t.Error("reported the size of an unreadable data directory")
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
