package access

import (
	"cmp"
	"slices"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/props"
	"github.com/qumine/server/pumpkintoml"
)

// Identity tells this server from others. Empty fields are unknown.
type Identity struct {
	// Server is unique to the server, but changes with its agent token.
	Server string
	// Host is the host name. It stays when the token changes, but another
	// server can have the same.
	Host string
}

// ownVolume reports whether this server ran on the volume before (see
// datadir.Host). A snapshot of another server names that one's host. Without
// a token, servers can't be told apart, and a new container has a new host.
func (id Identity) ownVolume(d *datadir.Dir) bool {
	host, err := datadir.ReadRegular(d.Root(), datadir.Host, 4<<10)
	return err == nil && len(host) > 0 && (id.Server == "" || string(host) == id.Host)
}

// claimVolume runs once the state is this server's: it vouches for it.
func (id Identity) claimVolume(d *datadir.Dir) error {
	if id.ownVolume(d) {
		return nil
	}
	return d.WriteFile(datadir.Host, []byte(id.Host), 0o644)
}

// Claim makes the recorded state this server's own, at every start, before
// anything reads it. The state travels with the world, and another server's
// generations say nothing about this one's access file.
//
// The recorded generation stands only if it can be this server's and the
// state describes a. Otherwise Prepare asserts a, and removes what the
// access file of the state's server added. Where it stands, so do changes
// made in game, except that an allowlist that a turns on can only be off on
// this server's own volume. Elsewhere, that can be older than a.
func (m *Manager) Claim(a *runtimev1.Access, id Identity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return err
	}
	return m.Dir.Update(func() error {
		own, foreign := owned(m.st.Server, id)
		volume := id.ownVolume(m.Dir)
		if !own && !volume {
			// Another server may have found these accounts, and they may
			// have been renamed since. On this server's own volume, only
			// its token changed, or an older runtime ran before.
			m.st.Resolved = map[string]string{}
		}
		if foreign || !m.unchanged(a) || !m.describes(a, own) {
			m.st.AppliedGeneration = 0
		} else if allowlistEnabled(a) && (!own || !volume) {
			if err := m.turnOnAllowlist(); err != nil {
				return err
			}
		}
		m.st.Server = cmp.Or(id.Server, m.st.Server)
		if err := m.Dir.SaveState(stateFile, m.st); err != nil {
			return err
		}
		return id.claimVolume(m.Dir)
	})
}

// owned compares the server a state names with this one. Without both,
// neither is certain.
func owned(server string, id Identity) (own, foreign bool) {
	known := server != "" && id.Server != ""
	return known && server == id.Server, known && server != id.Server
}

// describes reports whether a's lists are the ones last asserted. own is
// whether this server certainly recorded them.
func (m *Manager) describes(a *runtimev1.Access, own bool) bool {
	last, ops := m.st.Asserted, m.desiredOps(a)
	if m.Names && own {
		// It left out one whose name isn't theirs any more.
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
	own, foreign := owned(m.st.Server, id)
	if !own && !id.ownVolume(m.Dir) && !m.describesAccounts(a.Bedrock) {
		// Removed before a is asserted, or a name in a would get the XUID
		// that another server may have found for it.
		if len(m.st.Operators)+len(m.st.Allowlist) > 0 {
			if _, _, _, err := m.write(nil); err != nil {
				return err
			}
		}
		m.st = bedrockState{Managed: m.st.Managed}
	}
	if foreign || a.Generation != m.st.AppliedGeneration || !m.describes(a.Bedrock) {
		m.st.AppliedGeneration = 0
	}
	m.st.Server = cmp.Or(id.Server, m.st.Server)
	return m.Dir.Update(func() error {
		if err := m.Dir.SaveState(bedrockStateFile, m.st); err != nil {
			return err
		}
		return id.claimVolume(m.Dir)
	})
}

// describesAccounts reports whether the state has b's players, each with the
// XUID that b gives. The server can have found one for a name alone.
func (m *BedrockManager) describesAccounts(b *runtimev1.BedrockAccess) bool {
	want := new(BedrockManager).desired(b).players
	return slices.Equal(m.st.Allowlist, want) &&
		!slices.ContainsFunc(want, func(p runtimev1.BedrockPlayer) bool { return p.XUID == "" })
}

func (m *BedrockManager) describes(b *runtimev1.BedrockAccess) bool {
	want := m.desired(b)
	return slices.Equal(m.st.Allowlist, want.players) &&
		slices.EqualFunc(m.st.Operators, want.operators, func(xuid string, p runtimev1.BedrockPlayer) bool { return xuid == p.XUID })
}
