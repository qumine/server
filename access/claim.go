package access

import (
	"slices"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
)

// Claim makes the recorded state this server's own. The state travels with
// the world, and another server's generations say nothing about this one's
// access file. It runs at every start before anything reads the state. server
// is an ID of this server, or "" if it has none.
//
//   - A state this server recorded stays, also in a backup of its own.
//   - Another server's doesn't count as asserted, so Prepare asserts a and
//     removes what that server's access file added.
//   - One from an older runtime, which recorded no server, counts only if it
//     describes a.
func (m *Manager) Claim(a *runtimev1.Access, server string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return err
	}
	if server != "" && m.st.Server == server {
		return nil
	}
	foreign := server != "" && m.st.Server != ""
	if foreign {
		// Accounts may have been renamed since that server looked them up.
		m.st.Resolved = map[string]string{}
	}
	if foreign || !m.unchanged(a) || !m.describes(a) {
		m.st.AppliedGeneration, m.st.Asserted = 0, asserted{}
	}
	if server != "" {
		m.st.Server = server
	}
	return m.Dir.Update(func() error { return m.Dir.SaveState(stateFile, m.st) })
}

// describes reports whether a's lists are the ones last asserted. An
// allowlist that is off against a doesn't count: whether someone turned it
// off here or the world came that way, the server must not stay open.
func (m *Manager) describes(a *runtimev1.Access) bool {
	last, enabled := m.st.Asserted, allowlistEnabled(a)
	if last.AllowlistEnabled != enabled || !slices.Equal(last.Operators, m.desiredOps(a)) {
		return false
	}
	if on, ok := m.allowlistProperty(datadir.MaxConfigBytes); enabled && (!ok || !on) {
		return false
	}
	left := map[string]bool{}
	for _, p := range last.Allowlist {
		left[p.key()] = true
	}
	if a.Allowlist != nil {
		for _, p := range a.Allowlist.Players {
			uuid := m.playerUUID(p)
			if uuid == "" {
				continue // not looked up yet, so not asserted either
			}
			if !left[uuidKey(uuid)] {
				return false
			}
			delete(left, uuidKey(uuid))
		}
	}
	return len(left) == 0
}

// Claim is Manager.Claim for Bedrock, where every start sets the allowlist's
// switch anyway.
func (m *BedrockManager) Claim(a *runtimev1.Access, server string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return err
	}
	switch {
	case server != "" && m.st.Server == server:
		return nil
	case server != "" && m.st.Server != "":
		// Removed before a is asserted, or a name in a would get the XUID
		// that the other server found for it.
		if len(m.st.Operators)+len(m.st.Allowlist) > 0 {
			if _, _, _, err := m.write(nil); err != nil {
				return err
			}
		}
		m.st = bedrockState{Managed: m.st.Managed}
	case a.Generation != m.st.AppliedGeneration || !m.describes(a.Bedrock):
		m.st.AppliedGeneration = 0
	}
	if server != "" {
		m.st.Server = server
	}
	return m.Dir.Update(func() error { return m.Dir.SaveState(bedrockStateFile, m.st) })
}

func (m *BedrockManager) describes(b *runtimev1.BedrockAccess) bool {
	want := m.desired(b)
	return slices.EqualFunc(m.st.Operators, want.operators, func(xuid string, p runtimev1.BedrockPlayer) bool { return xuid == p.XUID }) &&
		slices.EqualFunc(m.st.Allowlist, want.players, samePlayer)
}
