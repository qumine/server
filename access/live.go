package access

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/console"
	"github.com/qumine/server/datadir"
)

type Console interface {
	Command(line string) error
	// WaitForLine sends command and returns the first line match accepts.
	WaitForLine(ctx context.Context, command string, match func(line string) bool) (line string, sent bool, err error)
}

// ApplyLive applies a changed access file through console commands. A new
// generation is asserted against the files, so entries changed in game are
// set again; the same generation only adds players resolved since. op and
// deop run only for names the resolver confirms for their UUID and count once
// the server answers; failed commands and lookups are retried, everything
// else waits for the next start (see docs/runtime.md, "Access changes"). The
// generation counts as applied only once every listed entry is as listed.
func (m *Manager) ApplyLive(ctx context.Context, a *runtimev1.Access, con Console, opLevel int32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return err
	}
	c := &liveChange{m: m, con: con, opLevel: opLevel, uncertain: map[string]operator{}, granted: map[string]bool{}}
	for _, o := range m.st.UncertainOperators {
		c.uncertain[o.key()] = o
	}
	players, err := m.desiredPlayers(ctx, a)
	if err != nil {
		c.errs = append(c.errs, err)
	}
	if m.unchanged(a) {
		err := m.Dir.Update(func() error {
			added, err := m.addResolved(players)
			m.reload = m.reload || added
			return err
		})
		if err != nil {
			return errors.Join(append(c.errs, err)...)
		}
		c.reloadAllowlist()
		return c.save()
	}

	m.st.manage(a)
	if err := c.writeAllowlist(players); err != nil {
		return errors.Join(append(c.errs, err)...)
	}
	// Both always run: a failed allowlist command must not hold back operators.
	listed := c.applyAllowlist(a)
	opped := c.applyOperators(ctx, m.desiredOps(a))
	if listed && opped && len(m.st.UncertainOperators) == 0 {
		m.st.AppliedGeneration = a.Generation
		m.st.Asserted = asserted{Operators: slices.Clone(m.st.Operators), Allowlist: slices.Clone(m.st.Allowlist), AllowlistEnabled: allowlistEnabled(a)}
	}
	return c.save()
}

// liveChange is one ApplyLive call, under the Manager's lock. A failed
// command or lookup is collected in errs and does not stop the others.
type liveChange struct {
	m       *Manager
	con     Console
	opLevel int32 // what the "op" command grants
	// uncertain becomes the state's UncertainOperators.
	uncertain map[string]operator
	// granted are the accounts opped in this call. They stay recorded as
	// uncertain until the final save lists them among Operators: the save
	// before a later op must not drop them.
	granted map[string]bool
	errs    []error
}

func (c *liveChange) save() error {
	if err := c.m.Dir.SaveState(stateFile, c.m.st); err != nil {
		c.errs = append(c.errs, err)
	}
	return errors.Join(c.errs...)
}

func (c *liveChange) run(cmd string) bool {
	c.m.log().Info("applying access change", "command", cmd)
	if err := c.con.Command(cmd); err != nil {
		c.errs = append(c.errs, fmt.Errorf("%s: %w", cmd, err))
		return false
	}
	return true
}

func (c *liveChange) reloadAllowlist() {
	if c.m.reload && c.run("whitelist reload") {
		c.m.reload = false
	}
}

// writeAllowlist updates whitelist.json, which the server then has to reload.
func (c *liveChange) writeAllowlist(players []player) error {
	m := c.m
	if slices.Equal(players, m.st.Allowlist) && !m.playersMissing(players) {
		return nil
	}
	err := m.Dir.Update(func() error {
		current, err := readForUpdate(m, whitelistFile, append(m.st.knownPlayers(), players...)...)
		if err != nil {
			return err
		}
		if err := m.recordPending(nil, players); err != nil {
			return err
		}
		return writeEntries(m, whitelistFile, merge(current, m.st.Allowlist, players))
	})
	if err != nil {
		return err
	}
	m.st.Allowlist, m.reload = players, true
	return nil
}

// applyAllowlist reports whether the server took the list and its switch.
func (c *liveChange) applyAllowlist(a *runtimev1.Access) bool {
	m, enabled := c.m, allowlistEnabled(a)
	c.reloadAllowlist()
	if m.Pumpkin {
		return c.switchPumpkin(a) && !m.reload
	}
	if m.st.AllowlistEnabled != nil && *m.st.AllowlistEnabled == enabled && !m.allowlistPropertyDiffers(enabled) {
		return !m.reload
	}
	cmd := "whitelist off"
	if enabled {
		cmd = "whitelist on"
	}
	if !c.run(cmd) {
		return false
	}
	m.st.AllowlistEnabled = &enabled
	return !m.reload
}

// applyOperators reports whether every operator is as listed once the
// commands ran. One whose command failed keeps its previous entry.
func (c *liveChange) applyOperators(ctx context.Context, desired []operator) bool {
	m := c.m
	complete := true
	// Listed operators are compared with ops.json, so one removed or
	// changed in game is set again. Without a readable ops.json, with the
	// state, as the next start writes the file.
	inFile, err := m.fileOps(desired)
	if err != nil {
		m.log().Warn("cannot read ops.json, comparing with the last applied operators", "err", err)
		complete = false
	}
	prev := map[string]operator{}
	for _, o := range m.st.Operators {
		prev[o.key()] = o
	}
	var ops []operator
	want := map[string]bool{}
	for _, d := range desired {
		k := d.key()
		want[k] = true
		recorded, inState := prev[k]
		current, exists := recorded, inState
		if inFile != nil {
			current, exists = inFile[k]
		}
		_, uncertain := c.uncertain[k]
		steps := opSteps(current, d, exists, uncertain, c.opLevel)
		ok := c.setOps(ctx, steps)
		switch {
		case ok:
			ops = append(ops, d)
		case exists:
			ops = append(ops, current)
		case inState:
			ops = append(ops, recorded)
		}
		if !ok || !exact(steps, exists, current, d, c.opLevel) {
			complete = false
		}
	}

	managed := slices.Clone(m.st.Operators)
	for _, o := range sortedByKey(c.uncertain) {
		if _, ok := prev[o.key()]; !ok {
			managed = append(managed, o)
		}
	}
	for _, o := range managed {
		if want[o.key()] {
			continue
		}
		if c.setOps(ctx, []opStep{{deop: true, op: o}}) {
			left, err := m.fileOps(nil)
			if _, ok := left[o.key()]; ok || err != nil {
				m.st.RemovedOperators = append(m.st.RemovedOperators, o)
			}
			continue
		}
		complete = false
		if _, recorded := prev[o.key()]; recorded {
			ops = append(ops, o)
		}
	}
	for k := range c.granted {
		delete(c.uncertain, k)
	}
	m.st.Operators, m.st.UncertainOperators = ops, sortedByKey(c.uncertain)
	return complete
}

// opSteps returns the commands that bring an account from its current entry,
// if it exists, to the desired one. "op" grants exactly opLevel; any other
// level comes with the next start, so until then the account is deopped
// rather than left above its level.
func opSteps(current, desired operator, exists, uncertain bool, opLevel int32) []opStep {
	live := desired.Level >= opLevel
	switch {
	case live && (!exists || uncertain):
		return []opStep{{op: desired}}
	case uncertain: // it may have opLevel, above its own
		return []opStep{{deop: true, op: desired}}
	case exists && !live && desired.Level < current.Level:
		return []opStep{{deop: true, op: current}}
	case exists && live && current.Level != desired.Level:
		return []opStep{{deop: true, op: current}, {op: desired}}
	}
	return nil
}

// setOps runs the steps for one account, once every name in them is
// confirmed. It reports whether all of them were answered.
func (c *liveChange) setOps(ctx context.Context, steps []opStep) bool {
	for _, step := range steps {
		ok, err := c.m.confirm(ctx, step.op)
		if err != nil {
			c.errs = append(c.errs, err)
		}
		if !ok {
			return false
		}
	}
	for _, step := range steps {
		if err := c.send(ctx, step); err != nil {
			c.errs = append(c.errs, err)
			return false
		}
	}
	if len(steps) > 0 && !c.granted[steps[0].op.key()] {
		delete(c.uncertain, steps[0].op.key())
	}
	return true
}

// send runs one step and waits for the server's answer.
func (c *liveChange) send(ctx context.Context, step opStep) error {
	m := c.m
	cmd, match := step.command(m.Pumpkin)
	k := step.op.key()
	before, had := c.uncertain[k]
	undo := func() {
		if had {
			c.uncertain[k] = before
		} else {
			delete(c.uncertain, k)
		}
	}
	if !step.deop {
		// On disk before it is sent: the server may apply it even
		// if the agent dies before the answer.
		c.uncertain[k] = step.op
		m.st.UncertainOperators = sortedByKey(c.uncertain)
		if err := m.Dir.SaveState(stateFile, m.st); err != nil {
			undo()
			return fmt.Errorf("recording %s before %s: %w", step.op.Name, cmd, err)
		}
	}
	m.log().Info("applying access change", "command", cmd)
	wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, sent, err := c.con.WaitForLine(wctx, cmd, match)
	switch {
	case err == nil && !step.deop:
		c.granted[k] = true
	case sent && step.deop:
		// Until the steps complete, the account may be below its
		// recorded level: the next change applies its level.
		c.uncertain[k] = step.op
	case !sent && !step.deop:
		undo()
	}
	if err != nil {
		return fmt.Errorf("%s: %w", cmd, err)
	}
	return nil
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
func (m *Manager) fileOps(desired []operator) (map[string]operator, error) {
	list, err := readEntries(m, opsFile, maxMergeBytes, append(m.st.knownOps(), desired...)...)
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
	list, err := readEntries(m, whitelistFile, maxMergeBytes, append(m.st.knownPlayers(), players...)...)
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
// changed" means the account already is, or is not, an operator, which
// Pumpkin words differently. Before 1.13 the game answers "Opped", also for
// an operator, "De-opped", and "Could not de-op" for anyone else.
func (s opStep) command(pumpkin bool) (string, func(string) bool) {
	answer := console.Answer
	if pumpkin {
		answer = console.PlainAnswer
	}
	if s.deop {
		return "deop " + s.op.Name, answer("Made "+s.op.Name+" no longer a server operator", "Nothing changed. The player is not an operator",
			"De-opped "+s.op.Name, "Could not de-op "+s.op.Name)
	}
	return "op " + s.op.Name, answer("Made "+s.op.Name+" a server operator", "Nothing changed. The player already is an operator", "Nothing changed. The player is already an operator",
		"Opped "+s.op.Name)
}

// confirm reports whether o's name belongs to o's account now. Only a
// failed lookup is an error: it says nothing about who has the name.
func (m *Manager) confirm(ctx context.Context, o operator) (bool, error) {
	// Mojang has no Bedrock (Floodgate) names, which start with ".".
	if strings.HasPrefix(o.Name, ".") {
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
