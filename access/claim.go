package access

import (
	"errors"
	"io/fs"
	"path/filepath"
	"slices"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/props"
	"github.com/qumine/server/pumpkintoml"
)

// Identity tells this server from others in state that travels with the
// world. Empty fields are unknown.
type Identity struct {
	// Server is unique to the server, but changes with its agent token.
	Server string
	// Host stays when the token changes, but another server can have the same.
	Host string
}

// owner is the Identity that recorded a state, empty before v0.9.1.
type owner struct {
	Server string `json:"server,omitempty"`
	Host   string `json:"host,omitempty"`
}

func (o owner) is(id Identity) bool { return id.Server != "" && o.Server == id.Server }

func (o owner) other(id Identity) bool {
	return id.Server != "" && o.Server != "" && o.Server != id.Server
}

// movedHost reports whether o is another server, rather than this one before
// its agent token changed.
func (o owner) movedHost(id Identity) bool {
	return o.other(id) && (id.Host == "" || o.Host != id.Host)
}

func (o *owner) set(id Identity) {
	if id.Server != "" {
		*o = owner(id)
	}
}

// Claim makes the recorded state this server's own, at every start, before
// anything reads it. The state travels with the world, and another server's
// generations say nothing about this one's access file.
//
// The recorded generation stands only if it can be this server's and the
// state describes a. Otherwise Prepare asserts a, and removes what the
// access file of the state's server added. Where it stands, so do changes
// made in game, except that a world that was restored, or whose state names
// no server, can't turn off an allowlist that a turns on.
func (m *Manager) Claim(a *runtimev1.Access, id Identity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return err
	}
	restored := datadir.Exists(filepath.Join(m.Dir.Path, datadir.Restored))
	return m.Dir.Update(func() error {
		if m.st.movedHost(id) {
			// Accounts may have been renamed since that server found them.
			m.st.Resolved = map[string]string{}
		}
		if m.st.other(id) || !m.unchanged(a) || !m.describes(a) {
			m.st.AppliedGeneration = 0
		} else if allowlistEnabled(a) && (restored || !m.st.is(id)) {
			if err := m.turnOnAllowlist(); err != nil {
				return err
			}
		}
		m.st.set(id)
		if err := m.Dir.SaveState(stateFile, m.st); err != nil {
			return err
		}
		// Last: a killed start checks the switch again.
		if err := m.Dir.Root().Remove(datadir.Restored); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
}

// describes reports whether a's lists are the ones last asserted.
func (m *Manager) describes(a *runtimev1.Access) bool {
	last, ops := m.st.Asserted, m.desiredOps(a)
	if m.Names {
		// One whose name isn't theirs any more was left out.
		ops = slices.DeleteFunc(ops, func(o operator) bool { return !slices.Contains(last.Operators, o) })
	}
	if last.AllowlistEnabled != allowlistEnabled(a) || !slices.Equal(last.Operators, ops) {
		return false
	}
	recorded, listed := map[string]bool{}, map[string]bool{}
	for _, p := range last.Allowlist {
		recorded[p.key()] = true
	}
	if a.Allowlist != nil {
		for _, p := range a.Allowlist.Players {
			uuid := m.playerUUID(p)
			if uuid == "" {
				continue // not found yet, so not asserted either
			}
			if !recorded[uuidKey(uuid)] {
				return false
			}
			listed[uuidKey(uuid)] = true
		}
	}
	return len(recorded) == len(listed)
}

// turnOnAllowlist sets the switch in the game's settings if it is off.
func (m *Manager) turnOnAllowlist() error {
	if m.Pumpkin {
		return m.setPumpkinSwitch(true)
	}
	if on, ok := m.allowlistProperty(datadir.MaxConfigBytes); on || !ok {
		return nil // unless it is a boolean, setup sets it
	}
	data, err := datadir.ReadRegular(m.Dir.Root(), propertiesFile, datadir.MaxConfigBytes)
	if err != nil {
		return err
	}
	p := props.Parse(data)
	p.Set("white-list", "true")
	return m.Dir.WriteFile(propertiesFile, p.Bytes(), 0o644)
}

// setPumpkinSwitch runs under the directory's lock.
func (m *Manager) setPumpkinSwitch(on bool) error {
	cfg, err := pumpkintoml.Load(m.Dir)
	if err != nil {
		return err
	}
	if was, ok := cfg["white_list"].(bool); ok && was == on {
		return nil
	}
	cfg["white_list"] = on
	return pumpkintoml.Save(m.Dir, cfg)
}

// Claim is Manager.Claim for Bedrock, where every start sets the allowlist's
// switch.
func (m *BedrockManager) Claim(a *runtimev1.Access, id Identity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return err
	}
	if m.st.movedHost(id) {
		// Removed before a is asserted, or a name in a would get the XUID
		// that the other server found for it.
		if len(m.st.Operators)+len(m.st.Allowlist) > 0 {
			if _, _, _, err := m.write(nil); err != nil {
				return err
			}
		}
		m.st = bedrockState{Managed: m.st.Managed}
	}
	if m.st.other(id) || a.Generation != m.st.AppliedGeneration || !m.describes(a.Bedrock) {
		m.st.AppliedGeneration = 0
	}
	m.st.set(id)
	return m.Dir.Update(func() error { return m.Dir.SaveState(bedrockStateFile, m.st) })
}

func (m *BedrockManager) describes(b *runtimev1.BedrockAccess) bool {
	want := m.desired(b)
	return slices.Equal(m.st.Allowlist, want.players) &&
		slices.EqualFunc(m.st.Operators, want.operators, func(xuid string, p runtimev1.BedrockPlayer) bool { return xuid == p.XUID })
}
