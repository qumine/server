// Package access keeps ops.json and whitelist.json in line with the access
// file. The lists are asserted when the access file's generation changes:
// listed entries are made present, entries added in game are kept, and
// entries the runtime added are removed once unlisted. Between changes,
// in-game changes stand, also to listed entries, and Report describes them.
// While the server runs, changes go through console commands.
package access

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
)

const (
	opsFile       = "ops.json"
	whitelistFile = "whitelist.json"
	stateFile     = "access.json"
)

type state struct {
	// Server is the Identity.Server that recorded the state, "" before v0.9.1.
	Server    string     `json:"server,omitempty"`
	Operators []operator `json:"operators,omitempty"`
	// RemovedOperators were deopped live but may still be in ops.json, as
	// when the server knows the name as another account's. The next start
	// that asserts the lists drops them.
	RemovedOperators []operator `json:"removedOperators,omitempty"`
	// UncertainOperators may not be at their recorded level: an op whose
	// answer was missed may have been applied, and a deop may have been
	// applied without the op meant to follow it. They are the runtime's
	// like Operators until an answer settles it or the next start writes
	// ops.json.
	UncertainOperators []operator        `json:"uncertainOperators,omitempty"`
	Allowlist          []player          `json:"allowlist,omitempty"`
	AllowlistEnabled   *bool             `json:"allowlistEnabled,omitempty"`
	Resolved           map[string]string `json:"resolved,omitempty"`
	// AppliedGeneration is the generation of the access file whose lists
	// were last asserted in full, and Asserted what it lists. An access
	// file with this generation (other than 0) is not asserted again.
	AppliedGeneration int64    `json:"appliedGeneration,omitempty"`
	Asserted          asserted `json:"asserted"`
	// Managed: an access file listed operators or an allowlist once.
	Managed bool `json:"managed,omitempty"`
}

// asserted are the lists of the access file of AppliedGeneration, with
// the allowlist names resolved so far. Report compares the files with them.
type asserted struct {
	Operators        []operator `json:"operators,omitempty"`
	Allowlist        []player   `json:"allowlist,omitempty"`
	AllowlistEnabled bool       `json:"allowlistEnabled"`
}

type Manager struct {
	Dir      *datadir.Dir
	Resolver Resolver
	Log      *slog.Logger
	// Pumpkin keeps the lists in data/ and the allowlist's switch in
	// pumpkin.toml, which the server itself never updates.
	Pumpkin bool
	// Names: the game keeps lists of names (before 1.7.6).
	Names bool

	mu     sync.Mutex
	st     state
	loaded bool
	// reload: whitelist.json changed since the server last reloaded it.
	reload bool

	// reportMu guards cache; Report does not take mu.
	reportMu sync.Mutex
	cache    reportCache
}

func (m *Manager) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (m *Manager) load() error {
	if m.loaded {
		return nil
	}
	if err := m.Dir.LoadState(stateFile, &m.st); err != nil {
		return err
	}
	if m.st.Resolved == nil {
		m.st.Resolved = map[string]string{}
	}
	m.loaded = true
	return nil
}

// desiredPlayers resolves allowlist names without a UUID. Names that cannot
// be resolved yet are skipped. A failed lookup, unlike a name no account
// has, says nothing about the name, so it is returned instead of logged.
func (m *Manager) desiredPlayers(ctx context.Context, a *runtimev1.Access) ([]player, error) {
	if a.Allowlist == nil {
		return nil, nil
	}
	var out []player
	var errs []error
	for _, p := range a.Allowlist.Players {
		name := p.Name
		key := strings.ToLower(name)
		uuid := m.playerUUID(p)
		if uuid == "" && !strings.HasPrefix(name, ".") {
			rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			u, err := m.Resolver.Resolve(rctx, name)
			cancel()
			switch {
			case errors.Is(err, ErrNoAccount):
				m.log().Warn("cannot resolve allowlist player yet", "player", name, "err", err)
			case err != nil:
				errs = append(errs, fmt.Errorf("resolving allowlist player %s: %w", name, err))
			default:
				uuid = u
				// Kept, so a later owner of the name inherits nothing.
				m.st.Resolved[key] = u
			}
		}
		if uuid == "" {
			if strings.HasPrefix(name, ".") {
				m.log().Warn("allowlist entries for Bedrock (Floodgate) players need a uuid", "player", name)
			}
			continue
		}
		out = append(out, player{UUID: uuid, Name: name})
	}
	return out, errors.Join(errs...)
}

// playerUUID returns p's UUID, "" for a name not resolved yet.
func (m *Manager) playerUUID(p runtimev1.Player) string {
	return cmp.Or(p.UUID, m.st.Resolved[strings.ToLower(p.Name)])
}

func allowlistEnabled(a *runtimev1.Access) bool { return a.Allowlist != nil && a.Allowlist.Enabled }

// unchanged reports whether a's lists were asserted in full already, so
// in-game changes stand. Generation 0 (the standalone chart) is asserted at
// every change.
func (m *Manager) unchanged(a *runtimev1.Access) bool {
	return a.Generation != 0 && a.Generation == m.st.AppliedGeneration
}

// addResolved adds to whitelist.json the players whose name was resolved
// since the lists were asserted. Players added before stay as they are in
// the file: removed in game, they stay removed.
func (m *Manager) addResolved(players []player) (added bool, err error) {
	known := map[string]bool{}
	for _, p := range m.st.Allowlist {
		known[p.key()] = true
	}
	var resolved []player
	for _, p := range players {
		if !known[p.key()] {
			resolved = append(resolved, p)
		}
	}
	if len(resolved) == 0 {
		return false, nil
	}
	current, err := readForUpdate(m, whitelistFile, append(m.st.knownPlayers(), resolved...)...)
	if err != nil {
		return false, err
	}
	if err := writeEntries(m, whitelistFile, merge(current, nil, resolved)); err != nil {
		return false, err
	}
	m.st.Allowlist = append(m.st.Allowlist, resolved...)
	m.st.Asserted.Allowlist = append(m.st.Asserted.Allowlist, resolved...)
	return true, nil
}

// recordPending records entries about to be written as the runtime's own.
// Unrecorded, those of an interrupted start or change would pass for entries
// added in game, and stay once unlisted.
func (m *Manager) recordPending(ops []operator, players []player) error {
	st := m.st
	st.UncertainOperators = slices.Concat(st.UncertainOperators, ops)
	st.Allowlist = slices.Concat(st.Allowlist, players)
	return m.Dir.SaveState(stateFile, st)
}

// Prepare writes ops.json and whitelist.json before the server starts,
// when a's generation was not asserted yet; otherwise it leaves them as the
// game left them and only adds players resolved since. retry reports a
// failed lookup, whose player is left out until ApplyLive resolves it.
func (m *Manager) Prepare(ctx context.Context, a *runtimev1.Access) (retry bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return false, err
	}
	players, lookupErr := m.desiredPlayers(ctx, a)
	if lookupErr != nil {
		m.log().Warn("cannot resolve allowlist players yet", "err", lookupErr)
	}
	if m.unchanged(a) {
		err = m.Dir.Update(func() error {
			if _, err := m.addResolved(players); err != nil {
				return err
			}
			return m.Dir.SaveState(stateFile, m.st)
		})
		return lookupErr != nil && err == nil, err
	}
	ops := m.desiredOps(a)
	complete := true
	if m.Names {
		confirmed, err := m.confirmNames(ctx, ops)
		if err != nil {
			m.log().Warn("cannot confirm operators yet", "err", err)
			lookupErr, complete = errors.Join(lookupErr, err), false
		}
		ops = confirmed
	}
	prev := slices.Concat(m.st.Operators, m.st.RemovedOperators, m.st.UncertainOperators)
	err = m.Dir.Update(func() error {
		currentOps, err := readForUpdate(m, opsFile, append(m.st.knownOps(), ops...)...)
		if err != nil {
			return err
		}
		currentPlayers, err := readForUpdate(m, whitelistFile, append(m.st.knownPlayers(), players...)...)
		if err != nil {
			return err
		}
		// Validate both results before granting operators. A rejected
		// allowlist must not leave new operators outside the ownership record.
		opsData, err := renderEntries(m, opsFile, merge(currentOps, prev, ops))
		if err != nil {
			return err
		}
		listData, err := renderEntries(m, whitelistFile, merge(currentPlayers, m.st.Allowlist, players))
		if err != nil {
			return err
		}
		if !m.Names && !m.Pumpkin {
			if err := errors.Join(dropOldNames(m, opsFile, prev, ops), dropOldNames(m, whitelistFile, m.st.Allowlist, players)); err != nil {
				return err
			}
		}
		if err := m.recordPending(ops, players); err != nil {
			return err
		}
		if err := m.Dir.WriteFile(m.path(whitelistFile), listData, 0644); err != nil {
			return fmt.Errorf("writing %s: %w", m.path(whitelistFile), err)
		}
		if err := m.Dir.WriteFile(m.path(opsFile), opsData, 0644); err != nil {
			return fmt.Errorf("writing %s: %w", m.path(opsFile), err)
		}
		m.st.RemovedOperators, m.st.UncertainOperators = nil, nil
		m.st.manage(a)
		enabled := allowlistEnabled(a)
		m.st.Operators, m.st.Allowlist, m.st.AllowlistEnabled = ops, players, &enabled
		if complete { // else ApplyLive asserts them once the lookup works
			m.st.AppliedGeneration = a.Generation
			m.st.Asserted = asserted{Operators: slices.Clone(ops), Allowlist: slices.Clone(players), AllowlistEnabled: enabled}
		}
		return m.Dir.SaveState(stateFile, m.st)
	})
	return lookupErr != nil && err == nil, err
}
