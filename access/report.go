package access

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"uuid"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/props"
	"github.com/qumine/server/pumpkintoml"
)

const (
	propertiesFile = "server.properties"
	// maxListBytes caps each game file Report reads.
	maxListBytes = 1 << 20
	// maxReportedAdditions caps each list of additions (agent/v1
	// AccessReport); removals are never capped.
	maxReportedAdditions = 32
)

// playerName is the API's PlayerName (qumine.io/v1alpha1).
var playerName = regexp.MustCompile(`^(\.[A-Za-z0-9_]{1,15}|[A-Za-z0-9_]{1,16})$`)

// Unchanged reports whether a's lists were asserted in full already, so
// the next start leaves the in-game state standing. Setup keeps the
// server's white-list then.
func Unchanged(d *datadir.Dir, a *runtimev1.Access) (bool, error) {
	if a == nil || a.Generation == 0 {
		return false, nil
	}
	var st state
	if err := d.LoadState(stateFile, &st); err != nil {
		return false, err
	}
	return st.AppliedGeneration == a.Generation, nil
}

// readLimitedList, unlike readJSONList, never moves a file aside.
func readLimitedList[T any](d *datadir.Dir, name string, limit int64) ([]T, error) {
	data, err := datadir.ReadRegular(d.Root(), name, limit)
	if err != nil {
		return nil, err
	}
	var out []T
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// allowlistProperty returns server.properties' white-list, or pumpkin.toml's
// white_list, if set to a boolean.
func (m *Manager) allowlistProperty(limit int64) (enabled, ok bool) {
	if m.Pumpkin {
		return pumpkinSwitch(m.Dir)
	}
	data, err := datadir.ReadRegular(m.Dir.Root(), propertiesFile, limit)
	if err != nil {
		return false, false
	}
	v, ok := props.Parse(data).Get("white-list")
	if !ok {
		return false, false
	}
	enabled, err = strconv.ParseBool(strings.TrimSpace(v))
	return enabled, err == nil
}

// stamp identifies a file's content for the report cache.
type stamp struct {
	exists bool
	mod    int64
	size   int64
}

func (m *Manager) stamp(name string) stamp {
	fi, err := m.Dir.Root().Stat(name)
	if err != nil {
		return stamp{}
	}
	return stamp{exists: true, mod: fi.ModTime().UnixNano(), size: fi.Size()}
}

// reportCache is the last report, for files with the same stamps.
type reportCache struct {
	valid  bool
	stamps [4]stamp
	report *agentv1.AccessReport
}

// Report compares ops.json, whitelist.json and server.properties'
// white-list with the lists last asserted in full (agent/v1 AccessReport).
// It returns nil until lists were asserted in this data directory, and on
// Pumpkin until the access file listed something. It
// reads the state from disk, so any Manager on the directory reports the
// same, and it does not wait for an ApplyLive under way. The report is
// cached until one of the files' size or modification time changes.
func (m *Manager) Report() *agentv1.AccessReport {
	m.reportMu.Lock()
	defer m.reportMu.Unlock()
	stamps := [4]stamp{
		m.stamp(filepath.Join(datadir.StateDir, stateFile)),
		m.stamp(m.path(opsFile)), m.stamp(m.path(whitelistFile)), m.stamp(propertiesFile),
	}
	if m.Pumpkin {
		stamps[3] = m.stamp(pumpkintoml.File)
	}
	if !m.cache.valid || m.cache.stamps != stamps {
		m.cache = reportCache{valid: true, stamps: stamps, report: m.report()}
	}
	return cloneReport(m.cache.report)
}

func (m *Manager) report() *agentv1.AccessReport {
	var st state
	// The state repeats the lists, so it outgrows them.
	data, err := datadir.ReadRegular(m.Dir.Root(), filepath.Join(datadir.StateDir, stateFile), maxMergeBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = json.Unmarshal(data, &st)
	}
	if err != nil {
		return &agentv1.AccessReport{Error: fmt.Sprintf("%s/%s: %v", datadir.StateDir, stateFile, err)}
	}
	ref := st.Asserted
	if m.Pumpkin && !st.Managed {
		return nil // a platform from before Pumpkin had access lists can't take them over
	}
	r := &agentv1.AccessReport{Generation: st.AppliedGeneration}
	ops, err := readLimitedList[operator](m.Dir, m.path(opsFile), maxListBytes)
	if err != nil {
		r.Error = listError(m.path(opsFile), err)
		return r
	}
	players, err := readLimitedList[player](m.Dir, m.path(whitelistFile), maxListBytes)
	if err != nil {
		r.Error = listError(m.path(whitelistFile), err)
		return r
	}

	asserted := map[string]operator{}
	for _, o := range ref.Operators {
		asserted[o.key()] = o
	}
	seen := map[string]bool{}
	for _, o := range ops {
		u, err := uuid.Parse(o.UUID)
		if err != nil {
			r.Invalid++
			continue
		}
		k := uuidKey(o.UUID)
		if seen[k] {
			continue
		}
		seen[k] = true
		if a, ok := asserted[k]; ok && a.Level == o.Level && a.BypassesPlayerLimit == o.BypassesPlayerLimit {
			continue
		}
		if !playerName.MatchString(o.Name) || o.Level < 1 || o.Level > 4 {
			r.Invalid++
			continue
		}
		if len(r.OperatorsAdded) == maxReportedAdditions {
			r.MoreAdded++
			continue
		}
		r.OperatorsAdded = append(r.OperatorsAdded, agentv1.AccessOperator{
			UUID: u.String(), Name: o.Name, Level: o.Level, BypassesPlayerLimit: o.BypassesPlayerLimit,
		})
	}
	for _, o := range ref.Operators {
		if !seen[o.key()] {
			r.OperatorsRemoved = append(r.OperatorsRemoved, agentv1.AccessPlayer{UUID: o.UUID, Name: o.Name})
		}
	}

	// Allowlist names are compared by the UUID they resolved to; a name
	// not resolved is not in ref.Allowlist, so never reported removed.
	listed := map[string]bool{}
	for _, p := range ref.Allowlist {
		listed[p.key()] = true
	}
	seen = map[string]bool{}
	for _, p := range players {
		u, err := uuid.Parse(p.UUID)
		if err != nil {
			r.Invalid++
			continue
		}
		k := uuidKey(p.UUID)
		if seen[k] {
			continue
		}
		seen[k] = true
		if listed[k] {
			continue
		}
		if !playerName.MatchString(p.Name) {
			r.Invalid++
			continue
		}
		if len(r.PlayersAdded) == maxReportedAdditions {
			r.MoreAdded++
			continue
		}
		r.PlayersAdded = append(r.PlayersAdded, agentv1.AccessPlayer{UUID: u.String(), Name: p.Name})
	}
	for _, p := range ref.Allowlist {
		if !seen[p.key()] {
			r.PlayersRemoved = append(r.PlayersRemoved, agentv1.AccessPlayer{UUID: p.UUID, Name: p.Name})
		}
	}

	if v, ok := m.allowlistProperty(maxListBytes); ok && v != ref.AllowlistEnabled {
		r.AllowlistEnabled = &v
	}
	return r
}

func listError(name string, err error) string {
	if errors.Is(err, os.ErrNotExist) {
		return name + " is missing"
	}
	return fmt.Sprintf("%s: %v", name, err)
}

func cloneReport(r *agentv1.AccessReport) *agentv1.AccessReport {
	if r == nil {
		return nil
	}
	c := *r
	c.OperatorsAdded = slices.Clone(r.OperatorsAdded)
	c.OperatorsRemoved = slices.Clone(r.OperatorsRemoved)
	c.PlayersAdded = slices.Clone(r.PlayersAdded)
	c.PlayersRemoved = slices.Clone(r.PlayersRemoved)
	if r.AllowlistEnabled != nil {
		v := *r.AllowlistEnabled
		c.AllowlistEnabled = &v
	}
	return &c
}
