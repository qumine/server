// Package cgroup reads the container's resource limits and v2 usage
// statistics. With cgroup v2 and a private cgroup namespace (containerd's and
// CRI-O's default), /sys/fs/cgroup is the container's own cgroup, so the
// figures cover the agent and the server it runs, and nothing else.
//
// Usage figures are for display only (see api/agent/v1): plugin code in the
// same container can write to the same processes' memory.
package cgroup

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrUnavailable is returned without cgroup v2 statistics: on a cgroup v1
// node, or where the files are missing.
var ErrUnavailable = errors.New("cgroup v2 statistics unavailable")

type Reading struct {
	At time.Time
	// CPUUsageMicros is cpu.stat usage_usec: the CPU time of every process
	// in the cgroup, cumulative since the cgroup was created.
	CPUUsageMicros uint64
	// CPULimitMillis is cpu.max in millicores, 0 without a limit.
	CPULimitMillis int64
	// MemoryBytes is the working set: memory.current less inactive_file,
	// floored at 0, as the kubelet and `kubectl top` count it.
	MemoryBytes int64
	// MemoryLimitBytes is memory.max, 0 without a limit.
	MemoryLimitBytes int64
}

// Read reads the cgroup at root, "/sys/fs/cgroup" in a container. Missing
// cpu.stat or memory.current is ErrUnavailable; a file that is there but
// can't be parsed is another error. Without cpu.max or memory.max (the
// root cgroup) there is no limit, and without memory.stat the working set
// is all of memory.current.
func Read(root string) (Reading, error) {
	r := Reading{At: time.Now()}
	cpuStat, err := readFile(root, "cpu.stat", true)
	if err != nil {
		return Reading{}, err
	}
	if r.CPUUsageMicros, err = keyed(cpuStat, "usage_usec"); err != nil {
		return Reading{}, fmt.Errorf("cpu.stat: %w", err)
	}
	current, err := readFile(root, "memory.current", true)
	if err != nil {
		return Reading{}, err
	}
	used, err := parseInt(current)
	if err != nil {
		return Reading{}, fmt.Errorf("memory.current: %w", err)
	}

	if s, err := readFile(root, "cpu.max", false); err != nil {
		return Reading{}, err
	} else if s != "" {
		if r.CPULimitMillis, err = cpuMax(s); err != nil {
			return Reading{}, fmt.Errorf("cpu.max: %w", err)
		}
	}
	if s, err := readFile(root, "memory.max", false); err != nil {
		return Reading{}, err
	} else if s != "" && s != "max" {
		if r.MemoryLimitBytes, err = parseInt(s); err != nil {
			return Reading{}, fmt.Errorf("memory.max: %w", err)
		}
	}

	var inactive int64
	if s, err := readFile(root, "memory.stat", false); err != nil {
		return Reading{}, err
	} else if s != "" {
		v, err := keyed(s, "inactive_file")
		if err != nil {
			return Reading{}, fmt.Errorf("memory.stat: %w", err)
		}
		inactive = clampInt(v)
	}
	r.MemoryBytes = max(used-inactive, 0)
	return r, nil
}

// readFile returns the trimmed file, "" if it doesn't exist (an error
// wrapping ErrUnavailable if it's required).
func readFile(root, name string, required bool) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, name))
	if errors.Is(err, fs.ErrNotExist) {
		if required {
			return "", fmt.Errorf("%w: no %s", ErrUnavailable, name)
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// keyed returns key's value in a flat keyed file ("key value" lines).
func keyed(s, key string) (uint64, error) {
	for line := range strings.Lines(s) {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && k == key {
			return strconv.ParseUint(v, 10, 64)
		}
	}
	return 0, fmt.Errorf("no %s", key)
}

// MemoryLimit reads the hard limit independently of usage statistics.
// Zero means unavailable or unlimited, including the v1 sentinel near MaxInt64.
func MemoryLimit(root string) int64 {
	for _, name := range []string{"memory.max", "memory/memory.limit_in_bytes"} {
		s, err := readFile(root, name, false)
		if err != nil || s == "" {
			continue
		}
		n, err := parseInt(s)
		if err != nil || n > 1<<50 {
			return 0
		}
		return n
	}
	return 0
}

// ProcessorLimit rounds a finite CPU quota up to whole processors as HotSpot
// does. A missing or unlimited quota leaves processor detection to the JVM.
// CPU shares and Kubernetes requests are not limits.
func ProcessorLimit(root string) int {
	s, _ := readFile(root, "cpu.max", false)
	if s == "" {
		for _, dir := range []string{"cpu", "cpu,cpuacct", "cpuacct,cpu"} {
			q, _ := readFile(root, dir+"/cpu.cfs_quota_us", false)
			if q != "" {
				p, _ := readFile(root, dir+"/cpu.cfs_period_us", false)
				s = q + " " + p
				break
			}
		}
	}
	quota, period, err := cpuQuota(s)
	if err != nil || quota == 0 {
		return 0
	}
	return int(min(1+(quota-1)/period, math.MaxInt))
}

// Usage reports truncate to millicores. Keep the exact fraction for the
// processor count so even a quota just above a whole CPU rounds up.
func cpuMax(s string) (int64, error) {
	quota, period, err := cpuQuota(s)
	if err != nil || quota == 0 {
		return 0, err
	}
	return int64(quota * 1000 / period), nil
}

func cpuQuota(s string) (uint64, uint64, error) {
	fields := strings.Fields(s)
	if len(fields) == 1 && fields[0] == "max" {
		return 0, 0, nil
	}
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("%q isn't \"$MAX $PERIOD\"", s)
	}
	period, err := strconv.ParseUint(fields[1], 10, 63)
	if err != nil || period == 0 {
		return 0, 0, fmt.Errorf("period %q", fields[1])
	}
	if fields[0] == "max" {
		return 0, 0, nil
	}
	quota, err := strconv.ParseUint(fields[0], 10, 63)
	if err != nil || quota > math.MaxInt64/1000 {
		return 0, 0, fmt.Errorf("quota %q", fields[0])
	}
	return quota, period, nil
}

func parseInt(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("negative %d", n)
	}
	return n, nil
}

func clampInt(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}
