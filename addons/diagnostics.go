package addons

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/internal/zipguard"
)

// FabricScan covers only top-level metadata in selected server mods.
type FabricScan struct {
	Incomplete bool     `json:"incomplete"`
	Inspected  int      `json:"inspected"`
	Unchecked  []string `json:"unchecked,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	providers  map[string]string
	required   map[string]string
	bytes      int64
}

var modID = regexp.MustCompile("^[a-z][a-z0-9_-]{0,63}$")

func (s *FabricScan) InspectFile(name string, root *os.Root, file string) {
	f, n, err := datadir.OpenRegular(root, file)
	if err != nil {
		s.Unchecked = append(s.Unchecked, name)
		return
	}
	defer f.Close()
	s.Inspect(name, f, n)
}

func (s *FabricScan) Inspect(name string, r io.ReaderAt, size int64) {
	if zipguard.CheckJar(r, size) == nil {
		if z, err := zip.NewReader(r, size); err == nil {
			for _, f := range z.File {
				if f.Name == fabricModJSON && s.record(name, f) {
					return
				}
			}
		}
	}
	s.Unchecked = append(s.Unchecked, name)
}

func (s *FabricScan) record(name string, f *zip.File) bool {
	if f.UncompressedSize64 > 1<<20 || s.bytes+int64(f.UncompressedSize64) > 16<<20 {
		return false
	}
	s.bytes += int64(f.UncompressedSize64)
	r, err := f.Open()
	if err != nil {
		return false
	}
	defer r.Close()
	var m struct {
		ID          string
		Environment string
		Provides    []string
		Depends     map[string]json.RawMessage
	}
	data, err := io.ReadAll(io.LimitReader(r, 1<<20+1))
	if err != nil || json.Unmarshal(data, &m) != nil || !modID.MatchString(m.ID) {
		return false
	}
	s.Inspected++
	if m.Environment == "client" {
		s.warn(fmt.Sprintf("%s: client-only Fabric mod %s", name, m.ID))
		return true
	}
	if s.providers == nil {
		s.providers = map[string]string{"java": "", "minecraft": "", "fabricloader": ""}
		s.required = map[string]string{}
	}
	for _, id := range append(m.Provides, m.ID) {
		if !modID.MatchString(id) {
			continue
		}
		if prev := s.providers[id]; prev != "" && prev != name {
			s.warn(fmt.Sprintf("%s: duplicate Fabric id %s (also in %s)", name, id, prev))
		}
		s.providers[id] = name
	}
	for id := range m.Depends {
		if modID.MatchString(id) {
			s.required[id] = name
		}
	}
	return true
}

func (s *FabricScan) warn(message string) {
	if len(s.Warnings) < 256 {
		s.Warnings = append(s.Warnings, message)
	} else if len(s.Warnings) == 256 {
		s.Warnings = append(s.Warnings, "Further Fabric warnings omitted")
	}
}

// Finish checks dependencies after both addons and pack files have been seen.
func (s *FabricScan) Finish() {
	s.Incomplete = len(s.Unchecked) > 0
	for _, id := range slices.Sorted(maps.Keys(s.required)) {
		name := s.required[id]
		if _, ok := s.providers[id]; !ok {
			s.warn(fmt.Sprintf("%s: missing Fabric dependency %s in inspected server mods", name, id))
		}
	}
	slices.Sort(s.Unchecked)
	slices.Sort(s.Warnings)
}
