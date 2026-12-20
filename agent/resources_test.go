package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/cgroup"
	"github.com/qumine/server/gclog"
)

// fakeCgroup stands in for cgroup.Read.
type fakeCgroup struct {
	mu      sync.Mutex
	usage   uint64
	err     error
	reads   int
	running bool
}

func (f *fakeCgroup) read() (cgroup.Reading, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.err != nil {
		return cgroup.Reading{}, f.err
	}
	return cgroup.Reading{At: time.Now(), CPUUsageMicros: f.usage, CPULimitMillis: 2000,
		MemoryBytes: 300 << 20, MemoryLimitBytes: 1 << 30}, nil
}

func (f *fakeCgroup) set(fn func(f *fakeCgroup)) { f.mu.Lock(); fn(f); f.mu.Unlock() }

func (f *fakeCgroup) isRunning() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.running }

// fakeHeap stands in for the GC log follower.
type fakeHeap struct {
	mu     sync.Mutex
	heap   *gclog.Heap
	closed bool
}

func (f *fakeHeap) Poll(time.Time) *gclog.Heap {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.heap == nil {
		return nil
	}
	h := *f.heap
	return &h
}

func (f *fakeHeap) Close() error { f.mu.Lock(); f.closed = true; f.mu.Unlock(); return nil }

// startSampler runs a sampler on the fakes every 10 s until the test ends;
// stop ends it and waits.
func startSampler(t *testing.T, cg *fakeCgroup, heap *fakeHeap) (s *sampler, stop func()) {
	s = &sampler{interval: 10 * time.Second, read: cg.read, heap: heap, running: cg.isRunning,
		session: "s1", log: slog.New(slog.DiscardHandler)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.run(ctx) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return s, stop
}

// CPUMillis is the CPU used between the last two readings over the time
// between them; the first reading has only the counter.
func TestSamplerCPUFromTwoReadings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		cg, heap := &fakeCgroup{usage: 1_000_000, running: true}, &fakeHeap{}
		s, stop := startSampler(t, cg, heap)
		synctest.Wait()
		if r := s.get(); r != nil {
			t.Fatalf("resources before the first reading: %+v", r)
		}

		synctest.Sleep(10 * time.Second)
		want := agentv1.Resources{At: start.Add(10 * time.Second).UTC(), Session: "s1", CPUUsageMicros: 1_000_000,
			CPULimitMillis: 2000, MemoryBytes: 300 << 20, MemoryLimitBytes: 1 << 30}
		if r := s.get(); r == nil || *r != want {
			t.Fatalf("first reading %+v, want %+v", r, want)
		}

		cg.set(func(f *fakeCgroup) { f.usage = 6_000_000 }) // 5 s of CPU in 10 s
		synctest.Sleep(10 * time.Second)
		want.At, want.CPUUsageMicros, want.CPUMillis = start.Add(20*time.Second).UTC(), 6_000_000, 500
		if r := s.get(); r == nil || *r != want {
			t.Fatalf("second reading %+v, want %+v", r, want)
		}

		cg.set(func(f *fakeCgroup) { f.usage = 26_000_000 }) // 2 cores
		synctest.Sleep(10 * time.Second)
		if r := s.get(); r == nil || r.CPUMillis != 2000 || r.Session != "s1" {
			t.Fatalf("third reading %+v, want 2000m in session s1", r)
		}

		cg.set(func(f *fakeCgroup) { f.usage = 5 }) // a counter going back is no rate
		synctest.Sleep(10 * time.Second)
		if r := s.get(); r == nil || r.CPUMillis != 0 || r.CPUUsageMicros != 5 {
			t.Fatalf("after the counter went back %+v, want 0m", r)
		}
		stop()
		if !heap.closed {
			t.Error("the GC log follower wasn't closed")
		}
	})
}

// No resources (and no reads) before the server process runs, none once
// it exited, and no rate across the gap.
func TestSamplerOnlyWhileTheServerRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cg := &fakeCgroup{usage: 1_000_000}
		s, _ := startSampler(t, cg, &fakeHeap{})
		synctest.Sleep(30 * time.Second)
		if r := s.get(); r != nil || cg.reads != 0 {
			t.Fatalf("before the server ran: %+v after %d reads", r, cg.reads)
		}

		cg.set(func(f *fakeCgroup) { f.running = true })
		synctest.Sleep(20 * time.Second)
		if r := s.get(); r == nil || r.CPUMillis != 0 {
			t.Fatalf("while running: %+v", r)
		}

		cg.set(func(f *fakeCgroup) { f.running, f.usage = false, 2_000_000 })
		synctest.Sleep(10 * time.Second)
		if r := s.get(); r != nil {
			t.Fatalf("after the server exited: %+v", r)
		}

		cg.set(func(f *fakeCgroup) { f.running, f.usage = true, 3_000_000 })
		synctest.Sleep(10 * time.Second)
		if r := s.get(); r == nil || r.CPUMillis != 0 || r.CPUUsageMicros != 3_000_000 {
			t.Fatalf("running again: %+v, want the counter without a rate", r)
		}
	})
}

// A failed read reports no resources, and the next good one starts a new
// rate.
func TestSamplerReadFailure(t *testing.T) {
	for _, readErr := range []error{fmt.Errorf("%w: no cpu.stat", cgroup.ErrUnavailable), errors.New("cpu.stat: no usage_usec")} {
		t.Run(readErr.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cg := &fakeCgroup{usage: 1_000_000, running: true}
				gcAt := time.Now()
				heap := &fakeHeap{heap: &gclog.Heap{UsedBytes: 1, MaxBytes: 2, At: gcAt}}
				s, _ := startSampler(t, cg, heap)
				synctest.Sleep(20 * time.Second)
				want := agentv1.Heap{UsedBytes: 1, MaxBytes: 2, At: gcAt.UTC()}
				if r := s.get(); r == nil || r.Heap == nil || *r.Heap != want {
					t.Fatalf("before the failure: %+v, want heap %+v", r, want)
				}

				cg.set(func(f *fakeCgroup) { f.err = readErr })
				synctest.Sleep(10 * time.Second)
				if r := s.get(); r != nil {
					t.Fatalf("after a failed read: %+v", r)
				}

				cg.set(func(f *fakeCgroup) { f.err, f.usage = nil, 9_000_000 })
				synctest.Sleep(10 * time.Second)
				if r := s.get(); r == nil || r.CPUMillis != 0 {
					t.Fatalf("after the failure: %+v, want the counter without a rate", r)
				}
				synctest.Sleep(10 * time.Second)
				if r := s.get(); r == nil || r.CPUMillis != 0 || r.CPUUsageMicros != 9_000_000 {
					t.Fatalf("a reading later: %+v", r)
				}
			})
		})
	}
}

// The session is random per sampler, and so per agent process, which
// runs one.
func TestSamplerSession(t *testing.T) {
	st := &state{}
	a, b := newSampler(st, slog.New(slog.DiscardHandler)), newSampler(st, slog.New(slog.DiscardHandler))
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(a.session) || a.session == b.session {
		t.Errorf("sessions %q and %q", a.session, b.session)
	}
}

// fakeResources points the agent's sampler at a cgroup tree and a GC log
// in dir, so the tests read neither the machine's cgroup nor its /tmp.
func fakeResources(t *testing.T, dir string) (root, log string) {
	root, log = filepath.Join(dir, "cgroup"), filepath.Join(dir, "qumine-gc.log")
	oldRoot, oldLog, oldInterval := cgroupRoot, gcLogPath, resourcesInterval
	cgroupRoot, gcLogPath = root, log
	t.Cleanup(func() { cgroupRoot, gcLogPath, resourcesInterval = oldRoot, oldLog, oldInterval })
	return root, log
}
