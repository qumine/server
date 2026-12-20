// Package access keeps ops.json and whitelist.json in line with the access
// file. The lists are asserted when the access file's generation changes:
// listed entries are made present, entries added in game are kept, and
// entries the runtime added are removed once unlisted. Between changes,
// in-game changes stand, also to listed entries, and Report describes them.
// While the server runs, changes go through console commands.
package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/console"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
)

const (
	opsFile       = "ops.json"
	whitelistFile = "whitelist.json"
	stateFile     = "access.json"
)

// operator is an ops.json entry.
type operator struct {
	UUID                string `json:"uuid"`
	Name                string `json:"name"`
	Level               int32  `json:"level"`
	BypassesPlayerLimit bool   `json:"bypassesPlayerLimit"`
}

// player is a whitelist.json entry.
type player struct {
	UUID string `json:"uuid"`
	Name string `json:"name"`
}

type state struct {
	Operators []operator `json:"operators,omitempty"`
	// RemovedOperators were deopped live; the next start also drops them
	// from ops.json, in case the server never processed the command.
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
	AppliedGeneration int64     `json:"appliedGeneration,omitempty"`
	Asserted          *asserted `json:"asserted,omitempty"`
}

// asserted are the lists of the access file of AppliedGeneration, with
// the allowlist names resolved so far. Report compares the files with them.
type asserted struct {
	Operators        []operator `json:"operators,omitempty"`
	Allowlist        []player   `json:"allowlist,omitempty"`
	AllowlistEnabled bool       `json:"allowlistEnabled"`
}

// Resolver looks up the UUID of a player name. It returns ErrNoAccount
// when no account has the name; any other error is a failed lookup.
type Resolver interface {
	Resolve(ctx context.Context, name string) (string, error)
}

// ErrNoAccount means no Minecraft account has the name.
var ErrNoAccount = errors.New("no Minecraft account has this name")

type Console interface {
	Command(line string) error
	// WaitForLine sends command and returns the first line match accepts.
	WaitForLine(ctx context.Context, command string, match func(line string) bool) (line string, sent bool, err error)
}

type Manager struct {
	Dir      *datadir.Dir
	Resolver Resolver
	Log      *slog.Logger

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

func desiredOps(a *runtimev1.Access) []operator {
	var out []operator
	for _, o := range a.Operators {
		out = append(out, operator{UUID: o.UUID, Name: o.Name, Level: o.Level, BypassesPlayerLimit: o.BypassesPlayerLimit})
	}
	return out
}

// desiredPlayers resolves allowlist names without a UUID. Names that cannot
// be resolved yet are skipped. A failed lookup, unlike a name no account
// has, says nothing about the name, so it is returned too.
func (m *Manager) desiredPlayers(ctx context.Context, a *runtimev1.Access) ([]player, error) {
	if a.Allowlist == nil {
		return nil, nil
	}
	var out []player
	var errs []error
	for _, p := range a.Allowlist.Players {
		name := p.Name
		uuid := p.UUID
		key := strings.ToLower(name)
		if uuid == "" {
			uuid = m.st.Resolved[key]
		}
		if uuid == "" && m.Resolver != nil && !strings.HasPrefix(name, ".") {
			rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			u, err := m.Resolver.Resolve(rctx, name)
			cancel()
			if err != nil {
				m.log().Warn("cannot resolve allowlist player yet", "player", name, "err", err)
				if !errors.Is(err, ErrNoAccount) {
					errs = append(errs, fmt.Errorf("resolving allowlist player %s: %w", name, err))
				}
			} else {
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

func allowlistEnabled(a *runtimev1.Access) bool { return a.Allowlist != nil && a.Allowlist.Enabled }

// unchanged reports whether a's lists were asserted in full already, so
// in-game changes stand. Generation 0 (an older operator) is asserted at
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
	current, err := readJSONList[player](m.Dir, whitelistFile, m.log())
	if err != nil {
		return false, err
	}
	if err := writeJSONList(m.Dir, whitelistFile, merge(current, nil, resolved)); err != nil {
		return false, fmt.Errorf("writing whitelist.json: %w", err)
	}
	m.st.Allowlist = append(m.st.Allowlist, resolved...)
	if m.st.Asserted != nil {
		m.st.Asserted.Allowlist = append(m.st.Asserted.Allowlist, resolved...)
	}
	return true, nil
}

// Merging existing lists needs more headroom than the 1 MiB status report.
const maxMergeBytes = 16 << 20

// readJSONList reads ops.json or whitelist.json. The caller replaces the
// file, so one that cannot be read is first moved to <name>.bak.
func readJSONList[T any](d *datadir.Dir, name string, log *slog.Logger) ([]T, error) {
	data, err := datadir.ReadRegular(d.Root(), name, maxMergeBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if errors.Is(err, datadir.ErrChanged) || errors.Is(err, datadir.ErrReadLimit) {
		return nil, err
	}
	var out []T
	if err == nil {
		if err = json.Unmarshal(data, &out); err == nil {
			return out, nil
		}
	}
	log.Warn("moving unreadable list aside", "file", name, "to", name+".bak", "err", err)
	if err := d.Root().Rename(name, name+".bak"); err != nil {
		return nil, fmt.Errorf("moving unreadable %s aside: %w", name, err)
	}
	return nil, nil
}

func renderList[T any](name string, v []T) ([]byte, error) {
	if v == nil {
		v = []T{}
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(data) >= maxMergeBytes {
		return nil, fmt.Errorf("%s: %w", name, datadir.ErrReadLimit)
	}
	return append(data, '\n'), nil
}

func writeJSONList[T any](d *datadir.Dir, name string, v []T) error {
	data, err := renderList(name, v)
	if err != nil {
		return err
	}
	return d.WriteFile(name, data, 0644)
}

func uuidKey(u string) string { return strings.ToLower(strings.ReplaceAll(u, "-", "")) }

func (o operator) key() string { return uuidKey(o.UUID) }
func (p player) key() string   { return uuidKey(p.UUID) }

// merge returns current without the entries the runtime added before
// (prevManaged) that are no longer desired, with every desired entry
// upserted by UUID. Order is kept; new entries come last.
func merge[T interface{ key() string }](current, prevManaged, desired []T) []T {
	want := map[string]T{}
	for _, d := range desired {
		want[d.key()] = d
	}
	dropped := map[string]bool{}
	for _, p := range prevManaged {
		if _, ok := want[p.key()]; !ok {
			dropped[p.key()] = true
		}
	}
	var out []T
	seen := map[string]bool{}
	for _, c := range slices.Concat(current, desired) {
		k := c.key()
		if dropped[k] || seen[k] {
			continue
		}
		seen[k] = true
		if d, ok := want[k]; ok {
			c = d
		}
		out = append(out, c)
	}
	return out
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
	ops := desiredOps(a)
	players, lookupErr := m.desiredPlayers(ctx, a) // logged
	if m.unchanged(a) {
		err = m.Dir.Update(func() error {
			if _, err := m.addResolved(players); err != nil {
				return err
			}
			return m.Dir.SaveState(stateFile, m.st)
		})
		return lookupErr != nil && err == nil, err
	}
	prev := slices.Concat(m.st.Operators, m.st.RemovedOperators, m.st.UncertainOperators)
	err = m.Dir.Update(func() error {
		currentOps, err := readJSONList[operator](m.Dir, opsFile, m.log())
		if err != nil {
			return err
		}
		currentPlayers, err := readJSONList[player](m.Dir, whitelistFile, m.log())
		if err != nil {
			return err
		}
		// Validate both results before granting operators. A rejected
		// allowlist must not leave new operators outside the ownership record.
		opsData, err := renderList(opsFile, merge(currentOps, prev, ops))
		if err != nil {
			return err
		}
		listData, err := renderList(whitelistFile, merge(currentPlayers, m.st.Allowlist, players))
		if err != nil {
			return err
		}
		if err := m.Dir.WriteFile(whitelistFile, listData, 0644); err != nil {
			return fmt.Errorf("writing whitelist.json: %w", err)
		}
		if err := m.Dir.WriteFile(opsFile, opsData, 0644); err != nil {
			return fmt.Errorf("writing ops.json: %w", err)
		}
		m.st.RemovedOperators, m.st.UncertainOperators = nil, nil
		enabled := allowlistEnabled(a)
		m.st.Operators, m.st.Allowlist, m.st.AllowlistEnabled = ops, players, &enabled
		m.st.AppliedGeneration = a.Generation
		m.st.Asserted = &asserted{Operators: slices.Clone(ops), Allowlist: slices.Clone(players), AllowlistEnabled: enabled}
		return m.Dir.SaveState(stateFile, m.st)
	})
	return lookupErr != nil && err == nil, err
}

// ApplyLive applies a changed access file through console commands. A new
// generation is asserted against the files, so entries changed in game are
// set again; the same generation only adds players resolved since. op and
// deop run only for names the resolver confirms for their UUID and count once
// the server answers; failed commands and lookups are retried, everything
// else waits for the next start (see docs/reference.md, "Access changes"). The
// generation counts as applied only once every listed entry is as listed.
func (m *Manager) ApplyLive(ctx context.Context, a *runtimev1.Access, con Console, opLevel int32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return err
	}
	var errs []error
	uncertain := map[string]operator{}
	for _, o := range m.st.UncertainOperators {
		uncertain[o.key()] = o
	}
	// Accounts opped in this call stay recorded as uncertain until the final
	// save lists them among Operators: the save before a later op must not
	// drop them.
	granted := map[string]bool{}
	run := func(cmds ...string) bool {
		for _, cmd := range cmds {
			m.log().Info("applying access change", "command", cmd)
			if err := con.Command(cmd); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", cmd, err))
				return false
			}
		}
		return true
	}
	setOps := func(steps ...opStep) bool {
		for _, step := range steps {
			ok, err := m.confirm(ctx, step.op)
			if err != nil {
				errs = append(errs, err)
			}
			if !ok {
				return false
			}
		}
		for _, step := range steps {
			cmd, match := step.command()
			k := step.op.key()
			before, had := uncertain[k]
			undo := func() {
				if had {
					uncertain[k] = before
				} else {
					delete(uncertain, k)
				}
			}
			if !step.deop {
				// On disk before it is sent: the server may apply it even
				// if the agent dies before the answer.
				uncertain[k] = step.op
				m.st.UncertainOperators = sortedByKey(uncertain)
				if err := m.Dir.SaveState(stateFile, m.st); err != nil {
					undo()
					errs = append(errs, fmt.Errorf("recording %s before %s: %w", step.op.Name, cmd, err))
					return false
				}
			}
			m.log().Info("applying access change", "command", cmd)
			wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			_, sent, err := con.WaitForLine(wctx, cmd, match)
			cancel()
			switch {
			case err == nil && !step.deop:
				granted[k] = true
			case sent && step.deop:
				// Until the steps complete, the account may be below its
				// recorded level: the next change applies its level.
				uncertain[k] = step.op
			case !sent && !step.deop:
				undo()
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", cmd, err))
				return false
			}
		}
		if len(steps) > 0 && !granted[steps[0].op.key()] {
			delete(uncertain, steps[0].op.key())
		}
		return true
	}

	players, err := m.desiredPlayers(ctx, a)
	if err != nil {
		errs = append(errs, err)
	}
	if m.unchanged(a) {
		err := m.Dir.Update(func() error {
			added, err := m.addResolved(players)
			m.reload = m.reload || added
			return err
		})
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if m.reload && run("whitelist reload") {
			m.reload = false
		}
		if err := m.Dir.SaveState(stateFile, m.st); err != nil {
			errs = append(errs, err)
		}
		return errors.Join(errs...)
	}

	// complete: every listed entry is as listed once the commands ran.
	complete := true
	if !slices.Equal(players, m.st.Allowlist) || m.playersMissing(players) {
		err := m.Dir.Update(func() error {
			current, err := readJSONList[player](m.Dir, whitelistFile, m.log())
			if err != nil {
				return err
			}
			if err := writeJSONList(m.Dir, whitelistFile, merge(current, m.st.Allowlist, players)); err != nil {
				return fmt.Errorf("writing whitelist.json: %w", err)
			}
			return nil
		})
		if err != nil {
			return err
		}
		m.st.Allowlist, m.reload = players, true
	}
	if m.reload && run("whitelist reload") {
		m.reload = false
	}
	complete = complete && !m.reload
	enabled := allowlistEnabled(a)
	if m.st.AllowlistEnabled == nil || *m.st.AllowlistEnabled != enabled || m.allowlistPropertyDiffers(enabled) {
		cmd := "whitelist off"
		if enabled {
			cmd = "whitelist on"
		}
		if run(cmd) {
			m.st.AllowlistEnabled = &enabled
		} else {
			complete = false
		}
	}

	// Listed operators are compared with ops.json, so one removed or
	// changed in game is set again. Without a readable ops.json, with the
	// state, as the next start writes the file.
	inFile, err := m.fileOps()
	if err != nil {
		m.log().Warn("cannot read ops.json, comparing with the last applied operators", "err", err)
		complete = false
	}
	// An operator whose command failed keeps its previous entry.
	prev := map[string]operator{}
	for _, o := range m.st.Operators {
		prev[o.key()] = o
	}
	var ops []operator
	want := map[string]bool{}
	for _, d := range desiredOps(a) {
		k := d.key()
		want[k] = true
		recorded, inState := prev[k]
		p, existed := recorded, inState
		if inFile != nil {
			p, existed = inFile[k]
		}
		_, maybe := uncertain[k]
		live := d.Level >= opLevel // "op" grants exactly opLevel
		var steps []opStep
		switch {
		case (!existed || maybe) && live:
			steps = []opStep{{op: d}}
		case maybe:
			// It may have opLevel, above its own: deop now, the exact
			// level comes with the next start.
			steps = []opStep{{deop: true, op: d}}
		case existed && !live && d.Level < p.Level:
			// Below the current level: deop now, the exact level comes
			// with the next start.
			steps = []opStep{{deop: true, op: p}}
		case existed && live && p.Level != d.Level:
			steps = []opStep{{deop: true, op: p}, {op: d}}
		}
		ok := setOps(steps...)
		switch {
		case ok:
			ops = append(ops, d)
		case existed:
			ops = append(ops, p)
		case inState:
			ops = append(ops, recorded)
		}
		if !ok || !exact(steps, existed, p, d, opLevel) {
			complete = false
		}
	}
	managed := slices.Clone(m.st.Operators)
	for _, o := range sortedByKey(uncertain) {
		if _, ok := prev[o.key()]; !ok {
			managed = append(managed, o)
		}
	}
	for _, p := range managed {
		if want[p.key()] {
			continue
		}
		_, recorded := prev[p.key()]
		switch {
		case setOps(opStep{deop: true, op: p}):
			m.st.RemovedOperators = append(m.st.RemovedOperators, p)
		case recorded:
			ops = append(ops, p)
			complete = false
		default:
			complete = false
		}
	}
	for k := range granted {
		delete(uncertain, k)
	}
	m.st.Operators, m.st.UncertainOperators = ops, sortedByKey(uncertain)
	if complete && len(m.st.UncertainOperators) == 0 {
		m.st.AppliedGeneration = a.Generation
		m.st.Asserted = &asserted{Operators: slices.Clone(ops), Allowlist: slices.Clone(m.st.Allowlist), AllowlistEnabled: enabled}
	}
	if err := m.Dir.SaveState(stateFile, m.st); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// exact reports whether the listed operator d is in ops.json as listed
// once steps ran: op grants opLevel without bypassesPlayerLimit, other
// levels and the bypass wait for the next start.
func exact(steps []opStep, existed bool, p, d operator, opLevel int32) bool {
	if len(steps) == 0 {
		return existed && p.Level == d.Level && p.BypassesPlayerLimit == d.BypassesPlayerLimit
	}
	return !steps[len(steps)-1].deop && d.Level == opLevel && !d.BypassesPlayerLimit
}

// fileOps returns ops.json by UUID key, without moving it aside.
func (m *Manager) fileOps() (map[string]operator, error) {
	list, err := readLimitedList[operator](m.Dir, opsFile, maxMergeBytes)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]operator{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]operator{}
	for _, o := range list {
		if _, ok := out[o.key()]; !ok {
			out[o.key()] = o
		}
	}
	return out, nil
}

// playersMissing reports whether whitelist.json lacks one of players, or
// cannot be read.
func (m *Manager) playersMissing(players []player) bool {
	list, err := readLimitedList[player](m.Dir, whitelistFile, maxMergeBytes)
	if err != nil {
		return len(players) > 0 || !errors.Is(err, os.ErrNotExist)
	}
	present := map[string]bool{}
	for _, p := range list {
		present[p.key()] = true
	}
	return slices.ContainsFunc(players, func(p player) bool { return !present[p.key()] })
}

// allowlistPropertyDiffers reports whether server.properties says white-list
// is other than enabled. Without the property, the state decides.
func (m *Manager) allowlistPropertyDiffers(enabled bool) bool {
	v, ok := m.allowlistProperty(datadir.MaxConfigBytes)
	return ok && v != enabled
}

func sortedByKey(m map[string]operator) []operator {
	return slices.SortedFunc(maps.Values(m), func(a, b operator) int { return strings.Compare(a.key(), b.key()) })
}

type opStep struct {
	deop bool
	op   operator
}

// command returns the console command and its answers (en_us); "Nothing
// changed" means the account already is, or is not, an operator.
func (s opStep) command() (string, func(string) bool) {
	if s.deop {
		return "deop " + s.op.Name, console.Answer("Made "+s.op.Name+" no longer a server operator", "Nothing changed. The player is not an operator")
	}
	return "op " + s.op.Name, console.Answer("Made "+s.op.Name+" a server operator", "Nothing changed. The player already is an operator")
}

// confirm reports whether o's name belongs to o's account now. Only a
// failed lookup is an error: it says nothing about who has the name.
func (m *Manager) confirm(ctx context.Context, o operator) (bool, error) {
	// Mojang has no Bedrock (Floodgate) names, which start with ".".
	if m.Resolver == nil || strings.HasPrefix(o.Name, ".") {
		m.log().Warn("cannot confirm an operator's account, the next start applies the change", "player", o.Name)
		return false, nil
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	u, err := m.Resolver.Resolve(rctx, o.Name)
	cancel()
	switch {
	case errors.Is(err, ErrNoAccount):
		m.log().Warn("no account has an operator's name now, the next start applies the change", "player", o.Name, "uuid", o.UUID)
		return false, nil
	case err != nil:
		return false, fmt.Errorf("confirming the account of %s: %w", o.Name, err)
	case uuidKey(u) != o.key():
		m.log().Warn("an operator's name belongs to another account now, the next start applies the change", "player", o.Name, "uuid", o.UUID, "nameOwner", u)
		return false, nil
	}
	return true, nil
}

// MojangResolver resolves names with Mojang's profile API.
type MojangResolver struct {
	Client    *http.Client
	UserAgent string
	// BaseURLs are tried in order; the defaults are Mojang's endpoints.
	BaseURLs []string
}

var defaultProfileURLs = []string{
	"https://api.minecraftservices.com/minecraft/profile/lookup/name/",
	"https://api.mojang.com/users/profiles/minecraft/",
}

// Resolve returns the canonical UUID of a player name.
func (r *MojangResolver) Resolve(ctx context.Context, name string) (string, error) {
	client := r.Client
	if client == nil {
		client = fetch.HTTPClient()
	}
	bases := r.BaseURLs
	if len(bases) == 0 {
		bases = defaultProfileURLs
	}
	var lastErr error
	for _, base := range bases {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+url.PathEscape(name), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", r.UserAgent)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent {
			return "", fmt.Errorf("%q: %w", name, ErrNoAccount)
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("profile lookup: HTTP %d", resp.StatusCode)
			continue
		}
		var p struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			lastErr = err
			continue
		}
		id, err := uuid.Parse(p.ID)
		if err != nil {
			lastErr = fmt.Errorf("profile lookup: %w", err)
			continue
		}
		return id.String(), nil
	}
	return "", lastErr
}
