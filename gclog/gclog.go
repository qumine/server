// Package gclog follows the JVM's GC log for the heap in use after the last
// collection. Container memory also includes native allocations and the
// agent, and a JVM can grow its committed heap after startup.
//
// jvm passes -Xlog:gc,gc+init to a file in /tmp, rotated by the JVM
// (filecount=2). The parser knows G1's and generational ZGC's summary lines
// and the max capacity line of both, as JDK 21 and 25 write them (see
// testdata). Java 11's G1 writes the same summaries but no max capacity, so
// jvm.MaxHeap estimates it. A log it doesn't recognize gives no heap rather
// than a wrong one. Like everything the agent reports, the heap is for
// display only: plugin code in the container can write to the same file.
package gclog

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"syscall"
	"time"
)

// Heap is the heap after the last collection.
type Heap struct {
	UsedBytes int64
	// MaxBytes is the JVM's max heap capacity, estimated if it isn't logged.
	MaxBytes int64
	// At is when the follower read the collection's line.
	At time.Time
}

const (
	// maxLine bounds a line; the JVM's are under 200 bytes.
	maxLine = 4096
	// readLimit bounds the bytes one Poll reads; the JVM writes at most
	// about 2 MiB (two files) between rotations.
	readLimit = 4 << 20
)

// Follower follows the log at a path across the JVM's rotations. It isn't
// safe for concurrent use.
type Follower struct {
	path  string
	limit int
	// earlier is the file at the path when the follower started: an
	// earlier JVM's log, ignored until the JVM replaces it.
	earlier os.FileInfo
	file    *os.File
	info    os.FileInfo
	partial []byte
	// skipping is set while discarding the rest of an overlong line.
	skipping bool
	estimate int64 // of the max, until maxBytes is read
	maxBytes int64
	heap     *Heap // replaced, never changed
}

// New returns a follower for the log at path. Create one per server
// process, before the JVM starts: a log already at the path is ignored
// until the JVM replaces it, since /tmp outlives a container restart and
// the JVM rotates an existing log away when it starts. estimate is the max
// heap to report if the JVM doesn't log it, 0 if unknown.
func New(path string, estimate int64) *Follower {
	f := &Follower{path: path, limit: readLimit, estimate: estimate}
	if fi, err := os.Stat(path); err == nil {
		f.earlier = fi
	}
	return f
}

// Poll reads what the JVM wrote since the last Poll and returns the latest
// heap, nil before the first collection or if the log isn't recognized.
// now is the time of the collections read in this Poll.
func (f *Follower) Poll(now time.Time) *Heap {
	budget := f.limit
	f.read(&budget, now)
	if fi, err := os.Stat(f.path); err == nil && fi.Mode().IsRegular() &&
		!os.SameFile(fi, f.info) && !os.SameFile(fi, f.earlier) {
		// Rotated, or created: what's left of the old file was read above.
		_ = f.Close()
		if f.open() {
			// Once the JVM deletes the earlier log, a new one can get its inode.
			f.earlier = nil
			f.read(&budget, now)
		}
	}
	return f.heap
}

func (f *Follower) Close() error {
	f.info = nil
	if f.file == nil {
		return nil
	}
	err := f.file.Close()
	f.file = nil
	return err
}

// open opens the path, only a regular file (non-blocking, so a FIFO put
// there can't block the agent).
func (f *Follower) open() bool {
	file, err := os.OpenFile(f.path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		file.Close()
		return false
	}
	f.file, f.info = file, fi
	f.partial, f.skipping = f.partial[:0], false
	return true
}

// read reads complete lines up to the budget.
func (f *Follower) read(budget *int, now time.Time) {
	var buf [32 << 10]byte
	for f.file != nil && *budget > 0 {
		n, err := f.file.Read(buf[:min(len(buf), *budget)])
		*budget -= n
		f.consume(buf[:n], now)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				_ = f.Close()
			}
			return
		}
		if n == 0 {
			return
		}
	}
}

func (f *Follower) consume(b []byte, now time.Time) {
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if f.skipping {
				return
			}
			if len(f.partial)+len(b) > maxLine {
				f.partial, f.skipping = f.partial[:0], true
				return
			}
			f.partial = append(f.partial, b...)
			return
		}
		if f.skipping {
			f.skipping = false
		} else if len(f.partial)+i <= maxLine {
			f.partial = append(f.partial, b[:i]...)
			f.line(f.partial, now)
		}
		f.partial = f.partial[:0]
		b = b[i+1:]
	}
}

// The JVM's decorations, ours ([uptime]) or a user's ([uptime][level][tags]).
const decorations = `^(?:\[[^\]]*\])*\s*`

var (
	// G1: GC(12) Pause Young (Normal) (G1 Evacuation Pause) 158M->14M(256M) 0.745ms
	// Its Remark and Cleanup pauses collect nothing.
	g1Line = regexp.MustCompile(decorations + `GC\(\d+\) Pause (?:Young|Full) .* (\d{1,15})([BKMGT])->(\d{1,15})([BKMGT])\((\d{1,15})([BKMGT])\) \d+(?:\.\d+)?ms$`)
	// ZGC: GC(2) Minor Collection (Allocation Rate) 200M(78%)->88M(34%) 0.014s
	zgcLine = regexp.MustCompile(decorations + `GC\(\d+\) .*Collection .* (\d{1,15})([BKMGT])\((\d{1,3})%\)->(\d{1,15})([BKMGT])\((\d{1,3})%\) \d+(?:\.\d+)?s$`)
	// G1 "Heap Max Capacity: 256M", ZGC "Max Capacity: 256M".
	maxLineRe = regexp.MustCompile(decorations + `(?:Heap )?Max Capacity: (\d{1,15})([BKMGT])$`)
)

func (f *Follower) line(b []byte, now time.Time) {
	b = bytes.TrimRight(b, " \r")
	if m := maxLineRe.FindSubmatch(b); m != nil {
		if n, ok := size(m[1], m[2]); ok && n > 0 {
			f.maxBytes = n
		}
		return
	}
	if m := g1Line.FindSubmatch(b); m != nil {
		after, ok1 := size(m[3], m[4])
		capacity, ok2 := size(m[5], m[6])
		if ok1 && ok2 {
			f.set(after, capacity, now)
		}
		return
	}
	if m := zgcLine.FindSubmatch(b); m != nil {
		before, ok1 := size(m[1], m[2])
		beforePct, _ := strconv.Atoi(string(m[3]))
		after, ok2 := size(m[4], m[5])
		afterPct, _ := strconv.Atoi(string(m[6]))
		if !ok1 || !ok2 {
			return
		}
		// Without the max capacity line, from the larger (more precise) share.
		n, pct := before, beforePct
		if afterPct > beforePct {
			n, pct = after, afterPct
		}
		var capacity int64
		if pct > 0 && n <= math.MaxInt64/100 {
			capacity = n * 100 / int64(pct)
		}
		f.set(after, capacity, now)
	}
}

// set records a collection; without a logged max it's the estimate, or the
// capacity if that is unknown or already exceeded.
func (f *Follower) set(after, capacity int64, now time.Time) {
	maxBytes := cmp.Or(f.maxBytes, max(f.estimate, capacity))
	if maxBytes <= 0 {
		return
	}
	f.heap = &Heap{UsedBytes: after, MaxBytes: maxBytes, At: now}
}

var units = map[byte]int64{'B': 1, 'K': 1 << 10, 'M': 1 << 20, 'G': 1 << 30, 'T': 1 << 40}

func size(digits, unit []byte) (int64, bool) {
	n, err := strconv.ParseInt(string(digits), 10, 64)
	u := units[unit[0]]
	if err != nil || n > math.MaxInt64/u {
		return 0, false
	}
	return n * u, true
}
