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
	f := New(path)
	t.Cleanup(func() { f.Close() })
	return f, path
}

func wantHeap(t *testing.T, got *Heap, used, maxBytes int64, at time.Time) {
	t.Helper()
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
		// A user's -Xlog:gc*:file=<the same file> after ours: their selection
		// and decorations replace ours, and the summary lines are still there.
		{"jdk25-g1-user-xlog.log", 81 * mib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, path := follow(t)
			write(t, path, fixture(t, tc.name))
			wantHeap(t, f.Poll(now), tc.used, 256*mib, now)
		})
	}
}

func TestNothingYet(t *testing.T) {
	f, path := follow(t)
	if h := f.Poll(now); h != nil {
		t.Fatalf("no file: heap = %+v", *h)
	}
	// The JVM has started, no collection yet.
	write(t, path, "[0.005s] Using G1\n[0.043s] Heap Max Capacity: 4G\n")
	if h := f.Poll(now); h != nil {
		t.Fatalf("no collection: heap = %+v", *h)
	}
	appendTo(t, path, "[0.414s] GC(0) Pause Young (Normal) (G1 Evacuation Pause) 72M->5M(4096M) 1.622ms\n")
	wantHeap(t, f.Poll(now), 5*mib, 4<<30, now)
}

// filecount=2: the JVM renames the full file to .0 or .1 and starts a new
// one. The rest of the old file is read first, and the max is kept.
func TestRotation(t *testing.T) {
	f, path := follow(t)
	write(t, path, fixture(t, "jdk21-zgc.log"))
	wantHeap(t, f.Poll(now), 204*mib, 256*mib, now)
	// The timestamp is the collection's, not the next poll's.
	wantHeap(t, f.Poll(now.Add(time.Second)), 204*mib, 256*mib, now)

	// Written to the old file just before the rotation; the new file has no
	// collection yet.
	appendTo(t, path, "[3.320s] GC(456) Minor Collection (Allocation Rate) 210M(82%)->70M(27%) 0.004s\n")
	rotate(t, path, path+".0", "[3.321s] GC(457) Minor Collection (Allocation Rate)\n")
	t1 := now.Add(10 * time.Second)
	wantHeap(t, f.Poll(t1), 70*mib, 256*mib, t1)

	appendTo(t, path, "[3.330s] GC(457) Minor Collection (Allocation Rate) 120M(47%)->60M(23%) 0.004s\n")
	rotate(t, path, path+".1", "[3.340s] GC(458) Minor Collection (Allocation Rate) 90M(35%)->50M(20%) 0.004s\n")
	t2 := t1.Add(10 * time.Second)
	wantHeap(t, f.Poll(t2), 50*mib, 256*mib, t2)

	// The JVM reuses .0, as filecount=2 does.
	rotate(t, path, path+".0", "[3.350s] GC(459) Minor Collection (Allocation Rate) 80M(31%)->40M(16%) 0.004s\n")
	t3 := t2.Add(10 * time.Second)
	wantHeap(t, f.Poll(t3), 40*mib, 256*mib, t3)
}

// A file truncated in place (not something the JVM does, but a copy or a
// user's tool may) is read again from its start.
func TestTruncated(t *testing.T) {
	f, path := follow(t)
	write(t, path, fixture(t, "jdk21-g1.log"))
	wantHeap(t, f.Poll(now), 93*mib, 256*mib, now)
	write(t, path, "[0.4s] GC(0) Pause Young (Normal) (G1 Evacuation Pause) 72M->6M(256M) 1.6ms\n")
	wantHeap(t, f.Poll(now), 6*mib, 256*mib, now)
}

// A log at the path when the follower starts is an earlier JVM's (/tmp
// outlives a container restart). It's ignored until the new JVM rotates it.
func TestEarlierRunIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qumine-gc.log")
	write(t, path, fixture(t, "jdk25-g1.log"))
	f := New(path)
	defer f.Close()
	if h := f.Poll(now); h != nil {
		t.Fatalf("earlier run's log read: %+v", *h)
	}
	appendTo(t, path, "[9.000s] GC(999) Pause Young (Normal) (G1 Evacuation Pause) 200M->100M(256M) 1.0ms\n")
	if h := f.Poll(now); h != nil {
		t.Fatalf("earlier run's log read: %+v", *h)
	}
	rotate(t, path, path+".0", fixture(t, "jdk25-zgc.log"))
	wantHeap(t, f.Poll(now), 112*mib, 256*mib, now)
}

// The JVM may be in the middle of a line; it's read once it's complete.
func TestPartialLine(t *testing.T) {
	f, path := follow(t)
	write(t, path, "[0.043s] Heap Max Capacity: 256M\n[0.414s] GC(0) Pause Young (Normal) (G1 Evacuation Pause) 72M->5M(256M) 1.6")
	if h := f.Poll(now); h != nil {
		t.Fatalf("partial line parsed: %+v", *h)
	}
	appendTo(t, path, "22ms\n[0.420s] GC(1) Pause Young (Normal) (G1 Evacua")
	wantHeap(t, f.Poll(now), 5*mib, 256*mib, now)
	appendTo(t, path, "tion Pause) 80M->7M(256M) 1.1ms\n")
	wantHeap(t, f.Poll(now), 7*mib, 256*mib, now)
}

// A format the parser doesn't know gives no heap rather than a wrong one.
func TestUnknownFormat(t *testing.T) {
	for name, log := range map[string]string{
		"garbage": "hello\nworld 12M->3M(64M)\n\x00\x01\x02\n",
		// The same numbers, shaped differently.
		"other": "[0.1s] GC(0) Pause Young 72M=>5M[256M] 1.6ms\n[0.2s] GC(1) Minor Collection (Allocation Rate) 26M->20M 0.01s\n",
		// Lines that look close: no unit, no time, an aborted collection.
		"close": "[0.1s] GC(0) Eden regions: 23->0(34)\n[0.2s] GC(1) Pause Young (Normal) 72M->5M(256M)\n[0.3s] GC(2) Minor Collection (Allocation Rate) Aborted\n",
	} {
		t.Run(name, func(t *testing.T) {
			f, path := follow(t)
			write(t, path, log)
			if h := f.Poll(now); h != nil {
				t.Fatalf("heap = %+v, want nil", *h)
			}
		})
	}
}

// Without the max capacity line (the follower started late), G1's size in
// parentheses and ZGC's percentage stand in.
func TestNoMaxLine(t *testing.T) {
	f, path := follow(t)
	write(t, path, "[3.400s] GC(509) Pause Young (Concurrent Start) (G1 Evacuation Pause) 140M->72M(216M) 0.462ms\n")
	wantHeap(t, f.Poll(now), 72*mib, 216*mib, now)

	f, path = follow(t)
	write(t, path, "[3.325s] GC(424) Minor Collection (Allocation Rate) 128M(50%)->64M(25%) 0.003s\n")
	wantHeap(t, f.Poll(now), 64*mib, 256*mib, now)
}

func TestUnits(t *testing.T) {
	f, path := follow(t)
	write(t, path, "[0.043s] Heap Max Capacity: 12G\n[1.0s] GC(0) Pause Full (System.gc()) 9000M->6144M(12288M) 20.5ms\n")
	wantHeap(t, f.Poll(now), 6<<30, 12<<30, now)
	appendTo(t, path, "[2.0s] GC(1) Pause Young (Normal) (G1 Evacuation Pause) 512K->1024B(4T) 1ms\n")
	wantHeap(t, f.Poll(now), 1024, 12<<30, now)
	// Too large to be bytes in an int64: ignored.
	appendTo(t, path, "[3.0s] GC(2) Pause Young (Normal) (G1 Evacuation Pause) 99999999999999999T->99999999999999999T(4T) 1ms\n")
	wantHeap(t, f.Poll(now), 1024, 12<<30, now)
}

// Plugin code shares the container and can put anything at the path. A
// FIFO or a directory must not block or break the agent.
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

	f, path = follow(t)
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if h := f.Poll(now); h != nil {
		t.Fatalf("heap = %+v", *h)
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
	wantHeap(t, f.Poll(now), 5*mib, 256*mib, now)
}

// One Poll reads at most limit bytes; the rest comes with the next ones.
func TestReadLimit(t *testing.T) {
	f, path := follow(t)
	f.limit = 64
	line := func(n int) string {
		return "[1.0s] GC(" + string(rune('0'+n)) + ") Pause Young (Normal) (G1 Evacuation Pause) 72M->" + string(rune('0'+n)) + "M(256M) 1.6ms\n"
	}
	write(t, path, line(1)+line(2)+line(3))
	var last *Heap
	for range 10 {
		last = f.Poll(now)
	}
	wantHeap(t, last, 3*mib, 256*mib, now)
}
