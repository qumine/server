package access

import (
	"path"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/pumpkintoml"
)

// pumpkinData is where Pumpkin keeps its lists, in the game's format.
const pumpkinData = "data"

func (m *Manager) path(name string) string {
	if m.Names {
		switch name {
		case opsFile:
			return opsNamesFile
		case whitelistFile:
			return whitelistNamesFile
		}
	}
	if m.Pumpkin {
		return path.Join(pumpkinData, name)
	}
	return name
}

// PumpkinAllowlist returns the white_list setup writes for a, or nil to keep
// the file's: a was asserted already, or it has no allowlist and the runtime
// never turned one on. Someone who manages the list in pumpkin.toml must not
// find their server open after an update. Report shows their switch once the
// platform manages the lists.
func PumpkinAllowlist(d *datadir.Dir, a *runtimev1.Access) (*bool, error) {
	if a == nil {
		return nil, nil
	}
	var st state
	if err := d.LoadState(stateFile, &st); err != nil {
		return nil, err
	}
	if a.Generation != 0 && a.Generation == st.AppliedGeneration {
		return nil, nil
	}
	return st.pumpkinAllowlist(a), nil
}

func (st *state) manage(a *runtimev1.Access) {
	st.Managed = st.Managed || len(a.Operators) > 0 || a.Allowlist != nil
}

func (st *state) pumpkinAllowlist(a *runtimev1.Access) *bool {
	if a.Allowlist == nil && (st.AllowlistEnabled == nil || !*st.AllowlistEnabled) {
		return nil
	}
	return new(allowlistEnabled(a))
}

// pumpkinSwitch returns pumpkin.toml's white_list, if set to a boolean.
func pumpkinSwitch(d *datadir.Dir) (enabled, ok bool) {
	cfg, err := pumpkintoml.Load(d)
	if err != nil {
		return false, false
	}
	enabled, ok = cfg["white_list"].(bool)
	return enabled, ok
}

// switchPumpkin turns the allowlist on or off now and in pumpkin.toml, since
// Pumpkin's command lasts until the next start only. For the same reason the
// file can't tell what the server does now, so the command always runs.
func (c *liveChange) switchPumpkin(a *runtimev1.Access) bool {
	m := c.m
	enabled := m.st.pumpkinAllowlist(a)
	if enabled == nil {
		m.st.AllowlistEnabled = new(false)
		return true
	}
	cmd := "whitelist off"
	if *enabled {
		cmd = "whitelist on"
	}
	if !c.run(cmd) {
		return false
	}
	err := m.Dir.Update(func() error {
		cfg, err := pumpkintoml.Load(m.Dir)
		if err != nil {
			return err
		}
		if was, ok := cfg["white_list"].(bool); ok && was == *enabled {
			return nil
		}
		cfg["white_list"] = *enabled
		return pumpkintoml.Save(m.Dir, cfg)
	})
	if err != nil {
		c.errs = append(c.errs, err)
		return false
	}
	m.st.AllowlistEnabled = enabled
	return true
}
