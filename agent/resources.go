package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/cgroup"
	"github.com/qumine/server/gclog"
	"github.com/qumine/server/jvm"
)

// Where the sampler reads, and how often; tests point them elsewhere.
var (
	cgroupRoot        = "/sys/fs/cgroup"
	gcLogPath         = jvm.GCLog
	resourcesInterval = 10 * time.Second
)

// heapSource is the GC log follower (gclog.Follower).
type heapSource interface {
	Poll(now time.Time) *gclog.Heap
	Close() error
}

// sampler reads the container's cgroup and the server's GC log every
// interval while the server process runs, for Status.Resources. Like
// everything the agent reports, the figures are for display only.
type sampler struct {
	interval time.Duration
	read     func() (cgroup.Reading, error)
	heap     heapSource
	running  func() bool // whether the server process runs
	// session is random per sampler, and the agent runs one per process,
	// so a reader recognizes a container restart's new CPU counter.
	session string
	log     *slog.Logger

	// Only run's goroutine uses prev and failing.
	prev    *cgroup.Reading // the last good reading while the server ran
	failing bool            // the last read failed, logged

	mu  sync.Mutex
	res *agentv1.Resources // replaced, never changed
}

// newSampler returns the sampler for the server process that st runs. It
// opens the GC log follower, so call it before the JVM starts.
func newSampler(st *state, log *slog.Logger) *sampler {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails
	return &sampler{
		interval: resourcesInterval,
		read:     func() (cgroup.Reading, error) { return cgroup.Read(cgroupRoot) },
		heap:     gclog.New(gcLogPath),
		running:  st.serverRuns,
		session:  hex.EncodeToString(b[:]),
		log:      log,
	}
}

// run samples until ctx ends.
func (s *sampler) run(ctx context.Context) {
	defer s.heap.Close()
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.sample()
	}
}

func (s *sampler) sample() {
	if !s.running() {
		s.prev = nil
		s.set(nil)
		return
	}
	r, err := s.read()
	heap := s.heap.Poll(time.Now())
	if err != nil {
		if !s.failing {
			if errors.Is(err, cgroup.ErrUnavailable) {
				s.log.Info("the container's CPU and memory are unavailable", "err", err)
			} else {
				s.log.Warn("reading the container's CPU and memory", "err", err)
			}
		}
		s.failing, s.prev = true, nil
		s.set(nil)
		return
	}
	s.failing = false
	res := &agentv1.Resources{
		At:               r.At.UTC(),
		Session:          s.session,
		CPUUsageMicros:   r.CPUUsageMicros,
		CPUMillis:        cpuMillis(s.prev, r),
		CPULimitMillis:   r.CPULimitMillis,
		MemoryBytes:      r.MemoryBytes,
		MemoryLimitBytes: r.MemoryLimitBytes,
	}
	if heap != nil {
		res.Heap = &agentv1.Heap{UsedBytes: heap.UsedBytes, MaxBytes: heap.MaxBytes, At: heap.At.UTC()}
	}
	s.prev = &r
	s.set(res)
}

// cpuMillis is the average CPU use between two readings in millicores, 0
// without a previous reading or when the counter went back.
func cpuMillis(prev *cgroup.Reading, r cgroup.Reading) int64 {
	if prev == nil || r.CPUUsageMicros < prev.CPUUsageMicros {
		return 0
	}
	wall := r.At.Sub(prev.At).Microseconds()
	used := r.CPUUsageMicros - prev.CPUUsageMicros
	if wall <= 0 || used > math.MaxUint64/1000 {
		return 0
	}
	return int64(min(used*1000/uint64(wall), math.MaxInt64))
}

func (s *sampler) set(res *agentv1.Resources) {
	s.mu.Lock()
	s.res = res
	s.mu.Unlock()
}

// get returns the latest sample, nil before the first one, after a failed
// read and while the server process doesn't run. A nil sampler (no server
// process) has none.
func (s *sampler) get() *agentv1.Resources {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.res
}

// serverRuns reports whether the server process runs, stopping or not.
func (s *state) serverRuns() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proc != nil && s.proc.Running()
}
