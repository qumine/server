package agent

import (
	"context"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/console"
)

// Native executables have no JVM. Ask only while ready, and suppress just
// the expected diagnostic reply for an outstanding request. Never derive
// tick work from the interval between ticks (which includes idle time).
var (
	pumpkinTicks = regexp.MustCompile(`^TPS: ([0-9.]+) MSPT: ([0-9.]+)ms$`)
	bedrockTime  = regexp.MustCompile(`^\[[0-9 :.-]+ INFO\] Gametime is ([0-9]+)$`)
	bedrockJoin  = regexp.MustCompile(`^\[[0-9 :.-]+ INFO\] Player (connected|disconnected): ([^,]+), xuid:`)
)

type nativeMetrics struct {
	state     *state
	requested time.Time
	baseline  time.Time
	gameTime  uint64
	names     map[string]bool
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
			if m.names == nil {
				m.names = map[string]bool{}
			}
			if match[1] == "disconnected" {
				delete(m.names, match[2])
			} else if len(m.names) < 256 && playerName.MatchString(match[2]) {
				m.names[match[2]] = true
			}
			names := make([]string, 0, len(m.names))
			for n := range m.names {
				names = append(names, n)
			}
			slices.Sort(names)
			s.roster = &agentv1.Roster{Names: names, Complete: true}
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
