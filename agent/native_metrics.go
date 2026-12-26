package agent

import (
	"context"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/access"
	"github.com/qumine/server/console"
)

// Native executables have no JVM. Ask only while ready, and suppress just
// the expected diagnostic reply for an outstanding request. Never derive
// tick work from the interval between ticks (which includes idle time).
var (
	pumpkinTicks = regexp.MustCompile(`^TPS: ([0-9.]+) MSPT: ([0-9.]+)ms$`)
	bedrockTime  = regexp.MustCompile(`^\[[0-9 :.-]+ INFO\] Gametime is ([0-9]+)$`)
	bedrockJoin  = regexp.MustCompile(`^\[[0-9 :.-]+ INFO\] Player (connected|disconnected): ([^,]+), xuid: ?([0-9]*)`)
)

type nativeMetrics struct {
	state     *state
	requested time.Time
	baseline  time.Time
	gameTime  uint64
	// players are the connected Bedrock players: XUIDs by name.
	players map[string]string
}

func (m *nativeMetrics) run(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !m.state.Ready() {
				continue
			}
			cmd := "tps"
			if m.state.bedrock {
				cmd = "time query gametime"
			}
			m.state.mu.Lock()
			m.requested = time.Now()
			m.state.mu.Unlock()
			if err := m.state.proc.Command(cmd); err != nil {
				return
			}
		}
	}
}

func (m *nativeMetrics) observe(line string) bool {
	s := m.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bedrock {
		if match := bedrockJoin.FindStringSubmatch(line); match != nil {
			if m.players == nil {
				m.players = map[string]string{}
			}
			if match[1] == "disconnected" {
				delete(m.players, match[2])
			} else {
				m.players[match[2]] = match[3]
			}
			s.online = map[string]string{}
			r := &agentv1.Roster{Names: []string{}, XUIDs: map[string]string{}, Complete: true}
			for _, name := range slices.Sorted(maps.Keys(m.players)) {
				id := m.players[name]
				if id != "" {
					s.online[id] = name
				}
				if len(r.Names) == 256 || !runtimev1.ValidGamertag(name) {
					continue
				}
				r.Names = append(r.Names, name)
				if id != "" {
					r.XUIDs[name] = id
				}
			}
			s.roster = r
		}
	}
	now := time.Now()
	if now.Sub(m.requested) > 3*time.Second {
		return false
	}
	if s.bedrock {
		match := bedrockTime.FindStringSubmatch(line)
		if match == nil {
			return false
		}
		game, err := strconv.ParseUint(match[1], 10, 64)
		if err != nil {
			return false
		}
		span := now.Sub(m.baseline).Seconds()
		if span >= 2 && span < 15 && game >= m.gameTime {
			rate := float64(game-m.gameTime) / span
			if rate <= 1000 {
				s.ticks = &agentv1.Ticks{At: now.UTC(), TPS: rate}
			}
		}
		m.baseline, m.gameTime = now, game
	} else {
		match := pumpkinTicks.FindStringSubmatch(strings.TrimSpace(line))
		if match == nil {
			return false
		}
		tps, e := strconv.ParseFloat(match[1], 64)
		mspt, f := strconv.ParseFloat(match[2], 64)
		if e != nil || f != nil || tps > 1000 || mspt > 60000 {
			return false
		}
		s.ticks = &agentv1.Ticks{At: now.UTC(), TPS: tps, MSPT: &mspt}
	}
	m.requested = time.Time{}
	return true
}

// onlinePlayers returns the connected Bedrock players' names by XUID.
func (s *state) onlinePlayers() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.online // replaced, never changed
}

// learnPlayers keeps the XUIDs the server finds for allowlisted names.
func learnPlayers(ctx context.Context, m *access.BedrockManager, interval time.Duration, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	failed := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := m.Learn()
		if err != nil && !failed {
			log.Warn("recording allowlisted players", "err", err)
		}
		failed = err != nil
	}
}

// setDifficulty applies the difficulty once Pumpkin accepts players: it never
// reads default_difficulty, and a new world is always Normal. A hardcore world
// is locked to Hard.
func setDifficulty(ctx context.Context, st *state, con *console.Console, difficulty string, interval time.Duration, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for !st.Ready() {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
	if err := con.Command("difficulty " + strings.ToLower(difficulty)); err != nil {
		log.Warn("setting the difficulty", "err", err)
	}
}
