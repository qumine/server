package agent

import (
	"context"
	"log/slog"
	"sync"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/access"
	"github.com/qumine/server/console"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/ping"
	"github.com/qumine/server/voice"
)

// state is shared by the API, the monitor and the main loop.
type state struct {
	voice     *voice.Bridge
	mu        sync.Mutex
	preparing bool
	proc      *console.Console // once started
	stopping  bool
	ready     bool
	failures  int
	lastPing  time.Time
	// onReady runs when the server answers for the first time, before it counts
	// as ready, and after each answer until it returns nil.
	onReady      func() error
	failingSince time.Time
	players      agentv1.Players
	ticks        *agentv1.Ticks
	roster       *agentv1.Roster
	sample       *agentv1.Roster
	bedrock      bool
	dataDir      string
	usage        usageCache
	install      agentv1.Installation
	question     *agentv1.Question
	resources    *sampler       // nil without a server process
	access       accessReporter // reported once the server was started
	// bedrockAccess replaces access on Bedrock, and online are the players
	// there: names by XUID.
	bedrockAccess *access.BedrockManager
	online        map[string]string
}

// observe records a transition or completed transfer. An interruption
// after first readiness is a health change, not another installation.
func (s *state) observe(p dist.Progress) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observeLocked(p)
}

// observeLocked lets the monitor publish first readiness and its timing
// as one snapshot.
func (s *state) observeLocked(p dist.Progress) {
	i := &s.install
	if i.Phase == "Ready" {
		return
	}
	if p.Phase != i.Phase {
		now := time.Now()
		ms := now.Sub(i.PhaseStartedAt).Milliseconds()
		switch i.Phase {
		case "CheckingCache":
			i.CheckCacheMillis += ms
		case "Downloading":
			i.DownloadMillis += ms
		case "Installing":
			i.InstallMillis += ms
		case "CheckingContent", "Resolving", "ApplyingContent":
			i.ContentMillis += ms
		case "Starting":
			i.StartupMillis += ms
		}
		i.Phase, i.PhaseStartedAt = p.Phase, now
	}
	if p.Cache != "" {
		i.Cache = p.Cache
	}
	if p.Source != "" {
		i.Source = p.Source
	}
	i.Artifact = p.Artifact
	if p.Verified {
		i.Downloads++
		i.DownloadBytes += p.Bytes
	}
	switch p.Mirror {
	case "hit":
		i.MirrorHits++
	case "miss":
		i.MirrorMisses++
	case "fallback":
		i.MirrorFallbacks++
	}
}

// accessReporter is the run's *access.Manager.
type accessReporter interface {
	Report() *agentv1.AccessReport
}

func (s *state) Ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proc != nil && s.proc.Running() && s.ready && !s.stopping
}

// Running reports whether the server runs and is not stopping, so the API
// takes console commands.
func (s *state) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proc != nil && s.proc.Running() && !s.stopping
}

// snapshotLocked copies in-memory readings. Only authenticated status requests
// need the access report, which can involve reading player files.
func (s *state) snapshotLocked() (agentv1.Status, accessReporter) {
	st := agentv1.Status{State: agentv1.StateStopped}
	if s.install.Phase != "" {
		snapshot := s.install
		st.Installation = &snapshot
	}
	if s.preparing {
		st.State = agentv1.StateStarting
	}
	var acc accessReporter
	if p := s.proc; p != nil {
		// The files were prepared: the server was started.
		acc = s.access
		st.StartedAt = p.StartedAt().UTC()
		if p.Running() {
			st.Resources = s.resources.get()
		}
		switch {
		case !p.Running():
			st.State = agentv1.StateStopped
		case s.stopping:
			st.State = agentv1.StateStopping
		case s.ready:
			st.State = agentv1.StateRunning
			st.Players = s.players
			if s.voice != nil {
				st.Voice = s.voice.Status()
			}
			st.Roster = s.sample
			if s.ticks != nil && time.Since(s.ticks.At) < 15*time.Second {
				st.Ticks = s.ticks
				if s.roster != nil && len(s.roster.Names) == int(s.players.Online) {
					st.Roster = s.roster
				}
			}
		default:
			st.State = agentv1.StateStarting
			if s.lastPing.IsZero() {
				st.Question = s.question
			}
		}
	}
	return st, acc
}

func (s *state) Status() agentv1.Status {
	s.mu.Lock()
	st, acc := s.snapshotLocked()
	started := s.proc != nil
	s.mu.Unlock()
	st.DataUsedBytes, _ = s.usage.sample(s.dataDir, true)
	if s.bedrockAccess != nil && started {
		st.BedrockAccess = s.bedrockAccess.Report()
	}
	if acc != nil {
		// Reads files, so without the lock.
		st.Access = acc.Report()
	}
	return st
}

// recordPing runs under mu. Startup failures count for diagnostics only.
func (s *state) recordPing(at time.Time, success bool, timeout time.Duration) bool {
	if success {
		s.ready, s.failures = true, 0
		s.lastPing, s.failingSince = at, time.Time{}
		return false
	}
	s.failures++
	if s.failures >= 3 {
		s.ready = false
	}
	if s.lastPing.IsZero() || timeout <= 0 || s.stopping {
		return false
	}
	if s.failingSince.IsZero() {
		s.failingSince = at
	}
	return !s.ready && at.Sub(s.failingSince) >= timeout
}

// monitor pings the server and tracks readiness and player counts.
func monitor(ctx context.Context, st *state, pingServer func(context.Context, string, bool) (*ping.Status, error), addr string, proxy bool, interval, readyInterval, timeout time.Duration, unresponsive chan<- time.Time, log *slog.Logger) {
	t := time.NewTimer(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		status, err := pingServer(pctx, addr, proxy)
		cancel()
		// Saved before anybody hears of it, and again if that fails.
		if err == nil && st.onReady != nil && st.onReady() == nil {
			st.onReady = nil
		}
		st.mu.Lock()
		was := st.ready
		at := time.Now()
		expired := st.recordPing(at, err == nil, timeout)
		if err == nil {
			st.sample = pingRoster(status)
			st.players = agentv1.Players{Online: status.Players.Online, Max: status.Players.Max}
		}
		now := st.ready
		var i agentv1.Installation
		if now && !was {
			st.observeLocked(dist.Progress{Phase: "Ready"})
			i = st.install
		}
		st.mu.Unlock()
		if now != was {
			if now {
				log.Info("server accepts players", "version", status.Version.Name,
					"cache", i.Cache, "source", i.Source,
					"verifiedDownloads", i.Downloads, "downloadBytes", i.DownloadBytes,
					"mirrorHits", i.MirrorHits, "mirrorMisses", i.MirrorMisses, "mirrorFallbacks", i.MirrorFallbacks,
					"checkCacheMs", i.CheckCacheMillis, "downloadMs", i.DownloadMillis,
					"installMs", i.InstallMillis, "contentMs", i.ContentMillis, "startupMs", i.StartupMillis)
			} else {
				log.Warn("server stopped answering status pings", "err", err)
			}
		}
		if expired {
			// Hand off synchronously so a recovery cannot leave a stale stop queued.
			select {
			case unresponsive <- at.Add(-timeout):
			case <-ctx.Done():
				return
			}
		}
		next := interval
		if now {
			next = max(interval, readyInterval)
		}
		t.Reset(next)
	}
}

func monitorSpace(ctx context.Context, dir string, log *slog.Logger) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	warned := false
	for {
		if available, total, ok := datadir.Space(dir); ok {
			low := available <= total/10
			if low && !warned {
				log.Warn("low data filesystem space", "availableBytes", available, "capacityBytes", total)
			}
			warned = low
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
