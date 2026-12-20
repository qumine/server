package cgroup

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The trees under testdata mirror /sys/fs/cgroup. v2-limits is a container's
// own files, copied verbatim from `docker run --cpus 0.5 -m 512m` on a
// cgroup v2 host; the other trees are the same shape with a shorter
// memory.stat, and change one thing each.
func TestRead(t *testing.T) {
	const (
		current = 4423680
		// inactive_file in the shorter memory.stat files.
		inactive = 290816
	)
	for _, tc := range []struct {
		tree string
		want Reading
	}{
		{"v2-limits", Reading{CPUUsageMicros: 37493, CPULimitMillis: 500, MemoryBytes: 2105344, MemoryLimitBytes: 512 << 20}},
		{"v2-limits-shorter", Reading{CPUUsageMicros: 20125, CPULimitMillis: 500, MemoryBytes: current - inactive, MemoryLimitBytes: 512 << 20}},
		{"v2-unlimited", Reading{CPUUsageMicros: 20125, MemoryBytes: current - inactive}},
		// The root cgroup has no cpu.max or memory.max.
		{"v2-root", Reading{CPUUsageMicros: 20125, MemoryBytes: current - inactive}},
		// Without memory.stat the working set is all of memory.current.
		{"v2-no-memory-stat", Reading{CPUUsageMicros: 20125, CPULimitMillis: 500, MemoryBytes: current, MemoryLimitBytes: 512 << 20}},
		// Floored at 0, never negative.
		{"inactive-over-current", Reading{CPUUsageMicros: 20125, CPULimitMillis: 500, MemoryBytes: 0, MemoryLimitBytes: 512 << 20}},
	} {
		t.Run(tc.tree, func(t *testing.T) {
			before := time.Now()
			got, err := Read("testdata/" + tc.tree)
			if err != nil {
				t.Fatal(err)
			}
			if got.At.Before(before) || got.At.After(time.Now()) {
				t.Errorf("At = %v, want the time of the read", got.At)
			}
			got.At = time.Time{}
			if got != tc.want {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestReadUnavailable(t *testing.T) {
	for _, root := range []string{"testdata/v1", t.TempDir(), "testdata/no-such-dir"} {
		if _, err := Read(root); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: err = %v, want ErrUnavailable", root, err)
		}
	}
}

// Startup needs only the limits. Usage statistics may be absent or malformed.
func TestContainerLimits(t *testing.T) {
	for _, tc := range []struct {
		tree string
		mem  int64
		cpus int
	}{
		{"v2-limits", 512 << 20, 1},
		{"v2-unlimited", 0, 0},
		{"v2-root", 0, 0},
		{"garbage-cpu-stat", 512 << 20, 1},
		{"garbage-memory-max", 0, 1},
		{"zero-period", 512 << 20, 0},
		{"v1", 0, 0}, // kernel's unlimited memory sentinel
	} {
		root := "testdata/" + tc.tree
		if mem, cpus := MemoryLimit(root), ProcessorLimit(root); mem != tc.mem || cpus != tc.cpus {
			t.Errorf("%s: got %d bytes and %d CPUs, want %d and %d", tc.tree, mem, cpus, tc.mem, tc.cpus)
		}
	}

	root := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		p := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("memory/memory.limit_in_bytes", "2147483648\n")
	write("cpu,cpuacct/cpu.cfs_quota_us", "200000\n")
	write("cpu,cpuacct/cpu.cfs_period_us", "100000\n")
	if mem, cpus := MemoryLimit(root), ProcessorLimit(root); mem != 2<<30 || cpus != 2 {
		t.Errorf("v1: got %d bytes and %d CPUs", mem, cpus)
	}
	write("cpu.max", "200001 100000\n")
	if got := ProcessorLimit(root); got != 3 {
		t.Errorf("fractional CPU quota rounded to %d, want 3", got)
	}
}

// A file that's there but unreadable is an error, not a zero.
func TestReadGarbage(t *testing.T) {
	for _, tree := range []string{"garbage-cpu-stat", "garbage-cpu-max", "garbage-memory-max", "zero-period"} {
		if r, err := Read("testdata/" + tree); err == nil {
			t.Errorf("%s: no error, read %+v", tree, r)
		} else if errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: err = %v, want a parse error", tree, err)
		}
	}
}

func TestCPUMax(t *testing.T) {
	for in, want := range map[string]int64{
		"50000 100000":  500,
		"200000 100000": 2000,
		"max 100000":    0,
		"max":           0,
		"150000 100000": 1500,
		"1000 100000":   10,
		"1 3":           333,
	} {
		got, err := cpuMax(in)
		if err != nil || got != want {
			t.Errorf("cpuMax(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "50000", "50000 0", "x 100000", "50000 y", "-5 100000", "1 2 3"} {
		if got, err := cpuMax(in); err == nil {
			t.Errorf("cpuMax(%q) = %d, want an error", in, got)
		}
	}
}

func TestInactiveCounterSaturates(t *testing.T) {
	if clampInt(math.MaxUint64) != math.MaxInt64 {
		t.Fatal("inactive_file must not wrap negative")
	}
}
