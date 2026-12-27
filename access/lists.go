package access

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/qumine/server/datadir"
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

// Merging existing lists needs more headroom than the 1 MiB status report.
const maxMergeBytes = 16 << 20

// readJSONList reads ops.json or whitelist.json. The caller replaces the
// file, so one that cannot be read is first moved to <name>.bak.
func readJSONList[T any](d *datadir.Dir, name string, log *slog.Logger) ([]T, error) {
	list, err := readLimitedList[T](d, name, maxMergeBytes)
	return list, moveAside(d, name, err, log)
}

// moveAside handles the error of reading a list that is about to be
// replaced. A list that does not exist is no error.
func moveAside(d *datadir.Dir, name string, err error, log *slog.Logger) error {
	switch {
	case err == nil, errors.Is(err, os.ErrNotExist):
		return nil
	case errors.Is(err, datadir.ErrChanged), errors.Is(err, datadir.ErrReadLimit):
		return err
	}
	log.Warn("moving unreadable list aside", "file", name, "to", name+".bak", "err", err)
	if err := d.Root().Rename(name, name+".bak"); err != nil {
		return fmt.Errorf("moving unreadable %s aside: %w", name, err)
	}
	return nil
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

func (o operator) key() string { return entryKey(o.UUID, o.Name) }

func (p player) key() string { return entryKey(p.UUID, p.Name) }

// entryKey is the UUID, or the name of an account that is only known by it.
func entryKey(u, name string) string {
	if u == "" {
		return "name " + nameKey(name)
	}
	return uuidKey(u)
}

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
