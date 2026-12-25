package gclog

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const mib = 1 << 20

var now = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func appendTo(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

// rotate does what the JVM does when the file is full or a new JVM starts:
// it renames the file and starts a new one.
func rotate(t *testing.T, path, archive, s string) {
	t.Helper()
	if err := os.Rename(path, archive); err != nil {
		t.Fatal(err)
	}
	write(t, path, s)
}

func follow(t *testing.T) (*Follower, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "qumine-gc.log")
	f := New(path, 512*mib) // the fixtures log the real maximum
	t.Cleanup(func() { f.Close() })
	return f, path
}

// wantHeap expects a heap with the fixtures' maximum of 256 MiB.
func wantHeap(t *testing.T, got *Heap, used int64, at time.Time) {
	t.Helper()
	const maxBytes = 256 * mib
	if got == nil {
		t.Fatalf("heap = nil, want %d of %d", used, maxBytes)
	}
	if got.UsedBytes != used || got.MaxBytes != maxBytes || !got.At.Equal(at) {
		t.Fatalf("heap = %+v, want used %d, max %d, at %v", *got, used, maxBytes, at)
	}
}

// The fixtures are the start and the end of real logs, written with the
// flag jvm passes (and production's GC flags) by eclipse-temurin
// 21 and 25 JDKs. The heap is the last collection's "after" value, and the
// maximum the JVM's max capacity, not G1's committed size in parentheses.
func TestFixtures(t *testing.T) {
	for _, tc := range []struct {
		name string
		used int64
	}{
		{"jdk21-g1.log", 93 * mib},
		{"jdk25-g1.log", 72 * mib}, // last line (216M) is less than the max
		{"jdk21-zgc.log", 204 * mib},
		{"jdk25-zgc.log", 112 * mib}, // the last collection was aborted
		// Written with -Xlog:gc*: more tags and decorations than jvm's flag
		// selects, and the summary lines are still there.
		{"jdk25-g1-user-xlog.log", 81 * mib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, path := follow(t)
			write(t, path, fixture(t, tc.name))
			wantHeap(t, f.Poll(now), tc.used, now)
		})
	}
}

// filecount=2: the JVM renames the full file to .0 or .1 and starts a new
// one. The rest of the old file is read first, and the max is kept.
func TestRotation(t *testing.T) {
	f, path := follow(t)
	write(t, path, fixture(t, "jdk21-zgc.log"))
	wantHeap(t, f.Poll(now), 204*mib, now)
	// The timestamp is the collection's, not the next poll's.
	wantHeap(t, f.Poll(now.Add(time.Second)), 204*mib, now)

	// Written to the old file just before the rotation; the new file has no
	// collection yet.
	appendTo(t, path, "[3.320s] GC(456) Minor Collection (Allocation Rate) 210M(82%)->70M(27%) 0.004s\n")
	rotate(t, path, path+".0", "[3.321s] GC(457) Minor Collection (Allocation Rate)\n")
	t1 := now.Add(10 * time.Second)
	wantHeap(t, f.Poll(t1), 70*mib, t1)

	appendTo(t, path, "[3.330s] GC(457) Minor Collection (Allocation Rate) 120M(47%)->60M(23%) 0.004s\n")
	rotate(t, path, path+".1", "[3.340s] GC(458) Minor Collection (Allocation Rate) 90M(35%)->50M(20%) 0.004s\n")
	t2 := t1.Add(10 * time.Second)
	wantHeap(t, f.Poll(t2), 50*mib, t2)

	// The JVM reuses .0, as filecount=2 does.
	rotate(t, path, path+".0", "[3.350s] GC(459) Minor Collection (Allocation Rate) 80M(31%)->40M(16%) 0.004s\n")
	t3 := t2.Add(10 * time.Second)
	wantHeap(t, f.Poll(t3), 40*mib, t3)
}

// A log at the path when the follower starts is an earlier JVM's (/tmp
// outlives a container restart). It's ignored until the new JVM rotates it.
func TestEarlierRunIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qumine-gc.log")
	write(t, path, fixture(t, "jdk25-g1.log"))
	f := New(path, 0)
	defer f.Close()
	if h := f.Poll(now); h != nil {
		t.Fatalf("earlier run's log read: %+v", *h)
	}
	appendTo(t, path, "[9.000s] GC(999) Pause Young (Normal) (G1 Evacuation Pause) 200M->100M(256M) 1.0ms\n")
	if h := f.Poll(now); h != nil {
		t.Fatalf("earlier run's log read: %+v", *h)
	}
	rotate(t, path, path+".0", fixture(t, "jdk25-zgc.log"))
	wantHeap(t, f.Poll(now), 112*mib, now)

	// The next rotation deletes the earlier log, and the file system can
	// give its inode to the new one.
	if err := os.Rename(path+".0", path); err != nil {
		t.Fatal(err)
	}
	write(t, path, "[9.100s] GC(9) Minor Collection (Allocation Rate) 80M(31%)->40M(16%) 0.004s\n")
	wantHeap(t, f.Poll(now), 40*mib, now)
}

// Remark and Cleanup pauses evacuate nothing, so their heap still has the
// garbage since the last collection.
func TestConcurrentPausesIgnored(t *testing.T) {
	log := fixture(t, "jdk25-g1.log")
	i := strings.Index(log, "Pause Cleanup 90M->90M")
	if i < 0 {
		t.Fatal("no Cleanup pause in the fixture")
	}
	f, path := follow(t)
	write(t, path, log[:i+strings.IndexByte(log[i:], '\n')+1])
	wantHeap(t, f.Poll(now), 34*mib, now)
}

// Java 11's G1 logs no maximum, only its committed heap in parentheses.
func TestEstimatedMax(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qumine-gc.log")
	f := New(path, 256*mib)
	defer f.Close()
	write(t, path, "[1.234s] GC(0) Pause Young (Normal) (G1 Evacuation Pause) 58M->14M(64M) 0.745ms\n")
	wantHeap(t, f.Poll(now), 14*mib, now)
}

// Plugin code shares the container and can put anything at the path. A
// FIFO must not block the agent.
func TestNotARegularFile(t *testing.T) {
	f, path := follow(t)
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan *Heap)
	go func() { done <- f.Poll(now) }()
	select {
	case h := <-done:
		if h != nil {
			t.Fatalf("heap = %+v", *h)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Poll blocked on a FIFO")
	}
}

// A line without an end doesn't grow without bound, and the lines after it
// still count.
func TestLongLine(t *testing.T) {
	f, path := follow(t)
	write(t, path, "[0.043s] Heap Max Capacity: 256M\n"+strings.Repeat("x", 3*maxLine))
	if h := f.Poll(now); h != nil {
		t.Fatalf("heap = %+v", *h)
	}
	if len(f.partial) > maxLine {
		t.Fatalf("kept %d bytes of one line", len(f.partial))
	}
	// The end of the long line, whose last bytes look like a summary.
	appendTo(t, path, strings.Repeat("y", maxLine)+" GC(0) Pause Young (Normal) 72M->9M(256M) 1.6ms\n")
	if h := f.Poll(now); h != nil {
		t.Fatalf("tail of a long line parsed: %+v", *h)
	}
	appendTo(t, path, "[0.414s] GC(1) Pause Young (Normal) (G1 Evacuation Pause) 72M->5M(256M) 1.6ms\n")
	wantHeap(t, f.Poll(now), 5*mib, now)
}

// One Poll reads at most limit bytes; the rest comes with the next ones.
func TestReadLimit(t *testing.T) {
	f, path := follow(t)
	f.limit = 64
	line := func(n int) string {
		return "[1.0s] GC(" + string(rune('0'+n)) + ") Pause Young (Normal) (G1 Evacuation Pause) 72M->" + string(rune('0'+n)) + "M(256M) 1.6ms\n"
	}
	write(t, path, "[0.043s] Heap Max Capacity: 256M\n"+line(1)+line(2)+line(3))
	var last *Heap
	for range 10 {
		last = f.Poll(now)
	}
	wantHeap(t, last, 3*mib, now)
}
