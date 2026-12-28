package access

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
)

const (
	permissionsFile  = "permissions.json"
	allowlistFile    = "allowlist.json"
	bedrockStateFile = "bedrock-access.json"

	bedrockOperator = "operator"
)

// permission is a permissions.json entry: operator, member or visitor.
type permission struct {
	Permission string `json:"permission"`
	XUID       string `json:"xuid"`
}

// allowed is an allowlist.json entry. The server adds the XUID when the
// player first joins, and lets in anyone with that XUID from then on, also
// after a rename.
type allowed struct {
	IgnoresPlayerLimit bool   `json:"ignoresPlayerLimit"`
	Name               string `json:"name"`
	XUID               string `json:"xuid,omitempty"`
}

// bedrockState is what the runtime added to the lists.
type bedrockState struct {
	// Server is as in state.
	Server    string   `json:"server,omitempty"`
	Operators []string `json:"operators,omitempty"`
	// Allowlist has the names of the access file, with the XUID the server
	// found for them. Once known it stays, so a later owner of the name
	// inherits nothing.
	Allowlist []runtimev1.BedrockPlayer `json:"allowlist,omitempty"`
	// AppliedGeneration is the generation last asserted in full.
	AppliedGeneration int64 `json:"appliedGeneration,omitempty"`
	// Managed: an access file had a Bedrock section once.
	Managed bool `json:"managed,omitempty"`
}

// BedrockManager keeps the files of Bedrock Dedicated Server in line with
// the access file, on the same terms as Manager: a new generation asserts
// the lists, and in-game changes stand until the next one. The server reads
// both files again on command, so all of it applies live.
type BedrockManager struct {
	Dir *datadir.Dir
	Log *slog.Logger
	// Online returns the connected players' names by XUID.
	Online func() map[string]string
	// AllowlistDefault is the switch while the access file has no allowlist.
	AllowlistDefault bool

	mu     sync.Mutex
	st     bedrockState
	loaded bool
}

// desiredBedrock is the content of an access file. Operators don't bypass
// Bedrock's allowlist as they do Java's, so they are on it too.
type desiredBedrock struct {
	operators, players []runtimev1.BedrockPlayer
	allowlist          bool
}

func (m *BedrockManager) desired(b *runtimev1.BedrockAccess) desiredBedrock {
	d := desiredBedrock{allowlist: m.AllowlistDefault}
	if b == nil {
		return d
	}
	d.operators = b.Operators
	if b.Allowlist == nil {
		return d
	}
	d.allowlist = b.Allowlist.Enabled
	for _, p := range slices.Concat(b.Operators, b.Allowlist.Players) {
		if p.XUID == "" {
			i := slices.IndexFunc(m.st.Allowlist, func(s runtimev1.BedrockPlayer) bool { return strings.EqualFold(s.Name, p.Name) })
			if i >= 0 {
				p.XUID = m.st.Allowlist[i].XUID
			}
		}
		if !slices.ContainsFunc(d.players, func(o runtimev1.BedrockPlayer) bool { return samePlayer(o, p) }) {
			d.players = append(d.players, p)
		}
	}
	return d
}

// samePlayer compares XUIDs, or names while one of them has none.
func samePlayer(a, b runtimev1.BedrockPlayer) bool {
	if a.XUID != "" && b.XUID != "" {
		return a.XUID == b.XUID
	}
	return strings.EqualFold(a.Name, b.Name)
}

func (a allowed) player() runtimev1.BedrockPlayer {
	return runtimev1.BedrockPlayer{XUID: a.XUID, Name: a.Name}
}

func (a allowed) in(list []runtimev1.BedrockPlayer) int {
	return slices.IndexFunc(list, func(p runtimev1.BedrockPlayer) bool { return samePlayer(p, a.player()) })
}

// mergePermissions makes the wanted players operators, and removes the
// operators the runtime added before. Other roles set by hand stay.
func mergePermissions(current []permission, added []string, want []runtimev1.BedrockPlayer) []permission {
	out := []permission{}
	seen := map[string]bool{}
	for _, c := range current {
		wanted := slices.ContainsFunc(want, func(p runtimev1.BedrockPlayer) bool { return p.XUID == c.XUID })
		if seen[c.XUID] || !wanted && c.Permission == bedrockOperator && slices.Contains(added, c.XUID) {
			continue
		}
		seen[c.XUID] = true
		if wanted {
			c.Permission = bedrockOperator
		}
		out = append(out, c)
	}
	for _, p := range want {
		if !seen[p.XUID] {
			seen[p.XUID] = true
			out = append(out, permission{Permission: bedrockOperator, XUID: p.XUID})
		}
	}
	return out
}

// mergeAllowed is merge for allowlist.json, whose entries may have no XUID
// yet. The server keeps the name of an entry with one.
func mergeAllowed(current []allowed, added, want []runtimev1.BedrockPlayer) []allowed {
	out := []allowed{}
	found := make([]bool, len(want))
	for _, c := range current {
		i := c.in(want)
		switch {
		case i < 0 && c.in(added) >= 0, i >= 0 && found[i]:
			continue
		case i >= 0:
			found[i] = true
			if c.XUID == "" {
				// The server compares names exactly, capitals included.
				c.Name, c.XUID = want[i].Name, want[i].XUID
			}
		}
		out = append(out, c)
	}
	for i, p := range want {
		if !found[i] {
			out = append(out, allowed{Name: p.Name, XUID: p.XUID})
		}
	}
	return out
}

func (m *BedrockManager) load() error {
	if m.loaded {
		return nil
	}
	if err := m.Dir.LoadState(bedrockStateFile, &m.st); err != nil {
		return err
	}
	m.loaded = true
	return nil
}

func (m *BedrockManager) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.New(slog.DiscardHandler)
}

// learn records the XUIDs the server found for names the runtime added.
func (m *BedrockManager) learn(current []allowed) (changed bool) {
	for i, p := range m.st.Allowlist {
		if p.XUID != "" {
			continue
		}
		for _, c := range current {
			if c.XUID != "" && strings.EqualFold(c.Name, p.Name) {
				m.st.Allowlist[i].XUID, changed = c.XUID, true
				break
			}
		}
	}
	return changed
}

// Learn is learn for a running server. It must see a player's XUID before
// they rename, so it runs regularly.
func (m *BedrockManager) Learn() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return err
	}
	if !slices.ContainsFunc(m.st.Allowlist, func(p runtimev1.BedrockPlayer) bool { return p.XUID == "" }) {
		return nil
	}
	current, err := readLimitedList[allowed](m.Dir, allowlistFile, maxMergeBytes)
	if err != nil || !m.learn(current) {
		// The server may be writing the file. The next call reads it.
		return nil
	}
	return m.Dir.SaveState(bedrockStateFile, m.st)
}

// begin reports whether a has lists to assert.
func (m *BedrockManager) begin(a *runtimev1.Access) (bool, error) {
	if err := m.load(); err != nil {
		return false, err
	}
	m.st.Managed = m.st.Managed || a.Bedrock != nil
	return m.st.Managed && (a.Generation == 0 || a.Generation != m.st.AppliedGeneration), nil
}

// write merges the lists into the files and returns what the allowlist then
// holds. Until finish, the state owns old and new entries alike: the server
// can bring back an old one when it saves its own copy.
func (m *BedrockManager) write(b *runtimev1.BedrockAccess) (want desiredBedrock, list []allowed, changed bool, err error) {
	err = m.Dir.Update(func() error {
		perms, err := readJSONList[permission](m.Dir, permissionsFile, m.log())
		if err != nil {
			return err
		}
		current, err := readJSONList[allowed](m.Dir, allowlistFile, m.log())
		if err != nil {
			return err
		}
		m.learn(current)
		want = m.desired(b)
		newPerms := mergePermissions(perms, m.st.Operators, want.operators)
		list = mergeAllowed(current, m.st.Allowlist, want.players)
		permsChanged := !slices.Equal(perms, newPerms) || !datadir.Exists(filepath.Join(m.Dir.Path, permissionsFile))
		listChanged := !slices.Equal(current, list) || !datadir.Exists(filepath.Join(m.Dir.Path, allowlistFile))
		changed = permsChanged || listChanged
		for _, p := range want.operators {
			if !slices.Contains(m.st.Operators, p.XUID) {
				m.st.Operators = append(m.st.Operators, p.XUID)
			}
		}
		for _, p := range want.players {
			if !slices.ContainsFunc(m.st.Allowlist, func(o runtimev1.BedrockPlayer) bool { return samePlayer(o, p) }) {
				m.st.Allowlist = append(m.st.Allowlist, p)
			}
		}
		// Recorded first: an entry the runtime doesn't know as its own
		// would stay for good.
		if err := m.Dir.SaveState(bedrockStateFile, m.st); err != nil {
			return err
		}
		if listChanged {
			if err := writeJSONList(m.Dir, allowlistFile, list); err != nil {
				return fmt.Errorf("writing %s: %w", allowlistFile, err)
			}
		}
		if permsChanged {
			if err := writeJSONList(m.Dir, permissionsFile, newPerms); err != nil {
				return fmt.Errorf("writing %s: %w", permissionsFile, err)
			}
		}
		return nil
	})
	return want, list, changed, err
}

func (m *BedrockManager) finish(a *runtimev1.Access, want desiredBedrock) error {
	m.st.Operators = nil
	for _, p := range want.operators {
		m.st.Operators = append(m.st.Operators, p.XUID)
	}
	m.st.Allowlist = slices.Clone(want.players)
	m.st.AppliedGeneration = a.Generation
	return m.Dir.SaveState(bedrockStateFile, m.st)
}

// Prepare writes both files before the server starts. The switch is a
// server.properties key, which the server never writes itself.
func (m *BedrockManager) Prepare(a *runtimev1.Access) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	assert, err := m.begin(a)
	if err != nil || !assert {
		return err
	}
	want, _, _, err := m.write(a.Bedrock)
	if err != nil {
		return err
	}
	return m.finish(a, want)
}

// ApplyLive asserts a changed access file on the running server. The server
// kicks nobody by itself when its allowlist changes.
func (m *BedrockManager) ApplyLive(ctx context.Context, a *runtimev1.Access, con Console) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	assert, err := m.begin(a)
	if err != nil || !assert {
		return err
	}
	if _, _, _, err := m.write(a.Bedrock); err != nil {
		return err
	}
	for range 3 {
		if err := m.command(ctx, con, "allowlist reload", "Allowlist reloaded from file"); err != nil {
			return err
		}
		if err := m.command(ctx, con, "permission reload", "Ops reloaded from file"); err != nil {
			return err
		}
		// The server saves its own copy when a player joins or someone
		// uses its commands, which can undo a write it had not read yet.
		want, list, changed, err := m.write(a.Bedrock)
		if err != nil {
			return err
		}
		if !changed {
			if err := m.switchAllowlist(ctx, con, want.allowlist); err != nil {
				return err
			}
			if want.allowlist {
				if err := m.kickUnlisted(ctx, con, list); err != nil {
					return err
				}
			}
			return m.finish(a, want)
		}
	}
	return errors.New("the server keeps changing its access files")
}

func (m *BedrockManager) switchAllowlist(ctx context.Context, con Console, on bool) error {
	if on {
		return m.command(ctx, con, "allowlist on", "Turned on the allowlist")
	}
	return m.command(ctx, con, "allowlist off", "Turned off the allowlist")
}

var bedrockInfo = regexp.MustCompile(`^\[[0-9 :.-]+ INFO\] `)

// command waits for the server's answer. Without one, the change is retried.
func (m *BedrockManager) command(ctx context.Context, con Console, cmd, answer string) error {
	m.log().Info("applying access change", "command", cmd)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, _, err := con.WaitForLine(ctx, cmd, func(line string) bool {
		prefix := bedrockInfo.FindString(line)
		return prefix != "" && strings.HasPrefix(line[len(prefix):], answer)
	})
	if err != nil {
		return fmt.Errorf("%s: %w", cmd, err)
	}
	return nil
}

// kickUnlisted removes the players the allowlist no longer lets in. It looks
// again after a second, for one who was joining and for failed kicks.
func (m *BedrockManager) kickUnlisted(ctx context.Context, con Console, list []allowed) error {
	left := 0
	for try := range 5 {
		left = 0
		for xuid, name := range m.Online() {
			if slices.ContainsFunc(list, func(a allowed) bool { return a.XUID == xuid || a.XUID == "" && a.Name == name }) {
				continue
			}
			left++
			m.log().Info("kicking a player who is not on the allowlist", "xuid", xuid)
			// By XUID: a name must match exactly, and can change.
			if err := con.Command(fmt.Sprintf("kick %q You are no longer on the allowlist.", xuid)); err != nil {
				return fmt.Errorf("kicking %s: %w", xuid, err)
			}
		}
		if left == 0 && try > 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("%d players not on the allowlist are still online", left)
}

const (
	maxReportedOperators = 64
	maxReportedPlayers   = 256
)

// Report returns the server's own lists, which hold in-game changes too. It
// reads all from disk, so it doesn't wait for an ApplyLive under way.
func (m *BedrockManager) Report() *agentv1.BedrockAccessReport {
	var st bedrockState
	stErr := m.Dir.LoadState(bedrockStateFile, &st)
	perms, permsErr := readLimitedList[permission](m.Dir, permissionsFile, maxListBytes)
	list, listErr := readLimitedList[allowed](m.Dir, allowlistFile, maxListBytes)
	r := &agentv1.BedrockAccessReport{Generation: st.AppliedGeneration}
	if permsErr != nil {
		permsErr = fmt.Errorf("%s: %w", permissionsFile, permsErr)
	}
	if listErr != nil {
		listErr = fmt.Errorf("%s: %w", allowlistFile, listErr)
	}
	if err := errors.Join(stErr, permsErr, listErr); err != nil {
		r.Error = err.Error()
	}
	names := map[string]string{}
	for _, a := range list {
		if !runtimev1.ValidGamertag(a.Name) || a.XUID != "" && !runtimev1.ValidXUID(a.XUID) || len(r.Allowlist) == maxReportedPlayers {
			r.More++
			continue
		}
		names[a.XUID] = a.Name
		r.Allowlist = append(r.Allowlist, agentv1.BedrockPlayer{XUID: a.XUID, Name: a.Name})
	}
	for _, p := range perms {
		switch {
		case p.Permission != bedrockOperator:
		case !runtimev1.ValidXUID(p.XUID) || len(r.Operators) == maxReportedOperators:
			r.More++
		default:
			r.Operators = append(r.Operators, agentv1.BedrockPlayer{XUID: p.XUID, Name: names[p.XUID]})
		}
	}
	return r
}
