package access

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
)

// Before 1.7.6 the game knows operators and allowlisted players by name
// alone, one per line. An operator has every permission.
const (
	opsNamesFile       = "ops.txt"
	whitelistNamesFile = "white-list.txt"
	fullLevel          = 4
)

func nameKey(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// readEntries reads the operators or allowlist. Entries of a list of names are
// those of known with the name, the last one first, or else have no UUID.
func readEntries[T operator | player](m *Manager, name string, limit int64, known ...T) ([]T, error) {
	if !m.Names {
		return readLimitedList[T](m.Dir, m.path(name), limit)
	}
	data, err := datadir.ReadRegular(m.Dir.Root(), m.path(name), limit)
	if err != nil {
		return nil, err
	}
	byName := map[string]T{}
	for _, k := range known {
		byName[nameKey(nameOf(k))] = k
	}
	var out []T
	for line := range strings.Lines(string(data)) {
		n := nameKey(line)
		if n == "" || strings.HasPrefix(n, "#") {
			continue
		}
		v, ok := byName[n]
		if !ok {
			switch p := any(&v).(type) {
			case *operator:
				*p = operator{Name: n, Level: fullLevel}
			case *player:
				*p = player{Name: n}
			}
			byName[n] = v
		}
		out = append(out, v)
	}
	return out, nil
}

// readForUpdate is readEntries for a file the caller replaces: one that cannot
// be read is first moved to <name>.bak.
func readForUpdate[T operator | player](m *Manager, name string, known ...T) ([]T, error) {
	list, err := readEntries(m, name, maxMergeBytes, known...)
	return list, moveAside(m.Dir, m.path(name), err, m.log())
}

func renderEntries[T operator | player](m *Manager, name string, v []T) ([]byte, error) {
	if !m.Names {
		return renderList(name, v)
	}
	var b strings.Builder
	for _, e := range v {
		b.WriteString(nameKey(nameOf(e)) + "\n") // in lower case, as the game writes it
	}
	if b.Len() >= maxMergeBytes {
		return nil, fmt.Errorf("%s: %w", m.path(name), datadir.ErrReadLimit)
	}
	return []byte(b.String()), nil
}

func writeEntries[T operator | player](m *Manager, name string, v []T) error {
	data, err := renderEntries(m, name, v)
	if err == nil {
		err = m.Dir.WriteFile(m.path(name), data, 0644)
	}
	if err != nil {
		return fmt.Errorf("writing %s: %w", m.path(name), err)
	}
	return nil
}

func nameOf[T operator | player](v T) string {
	switch v := any(v).(type) {
	case operator:
		return v.Name
	case player:
		return v.Name
	}
	return ""
}

// knownOps and knownPlayers are the entries st knows the account of.
func (st *state) knownOps() []operator {
	var out []operator
	for name, uuid := range st.Resolved {
		out = append(out, operator{UUID: uuid, Name: name, Level: fullLevel})
	}
	for _, l := range [][]operator{st.Asserted.Operators, st.RemovedOperators, st.UncertainOperators, st.Operators} {
		out = append(out, l...)
	}
	return out
}

func (st *state) knownPlayers() []player {
	var out []player
	for name, uuid := range st.Resolved {
		out = append(out, player{UUID: uuid, Name: name})
	}
	return append(append(out, st.Asserted.Allowlist...), st.Allowlist...)
}

// desiredOps are the listed operators. A list of names would grant every
// permission to one with a lower level, so those are left out.
func (m *Manager) desiredOps(a *runtimev1.Access) []operator {
	var out []operator
	for _, o := range a.Operators {
		if m.Names {
			if o.Level < fullLevel {
				m.log().Warn("this game version only has operators with every permission, so a lower level grants none", "player", o.Name, "level", o.Level)
				continue
			}
			o.BypassesPlayerLimit = false
		}
		out = append(out, operator{UUID: o.UUID, Name: o.Name, Level: o.Level, BypassesPlayerLimit: o.BypassesPlayerLimit})
	}
	return out
}

// confirmNames returns the operators to write to a list of names. One whose
// name belongs to another account now is left out, and so is a new one while
// the lookup fails, which is returned.
func (m *Manager) confirmNames(ctx context.Context, ops []operator) ([]operator, error) {
	had := map[string]bool{}
	for _, o := range m.st.Operators {
		had[o.key()+nameKey(o.Name)] = true
	}
	var out []operator
	var errs []error
	for _, o := range ops {
		ok, err := m.confirm(ctx, o)
		if err != nil {
			errs = append(errs, err)
			ok = had[o.key()+nameKey(o.Name)]
		}
		if ok {
			out = append(out, o)
		}
	}
	return out, errors.Join(errs...)
}

// dropOldNames takes the entries of prev that are not in desired out of a
// list of names an older version left. Since 1.7.6 the game adds such a list
// to its own at the next start, so they would come back.
func dropOldNames[T operator | player](m *Manager, name string, prev, desired []T) error {
	old := &Manager{Dir: m.Dir, Log: m.Log, Names: true}
	list, err := readEntries[T](old, name, maxMergeBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return moveAside(m.Dir, old.path(name), err, m.log())
	}
	keep := map[string]bool{}
	for _, d := range desired {
		keep[nameKey(nameOf(d))] = true
	}
	dropped := map[string]bool{}
	for _, p := range prev {
		dropped[nameKey(nameOf(p))] = !keep[nameKey(nameOf(p))]
	}
	kept := slices.DeleteFunc(slices.Clone(list), func(e T) bool { return dropped[nameKey(nameOf(e))] })
	if len(kept) == len(list) {
		return nil
	}
	return writeEntries(old, name, kept)
}
