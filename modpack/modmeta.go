package modpack

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/zipguard"
)

const (
	maxModMetaBytes = 1 << 20
	maxNestedDepth  = 4
	// All mods together may nest so many JARs, and so many bytes of those that
	// need a temporary copy. The largest pack we tried nests about 700.
	maxNestedJars  = 20_000
	maxNestedBytes = 2 << 30
	maxNestedJar   = 256 << 20
)

// loaderIDs are what mods call the game, the loaders and what comes with them.
var loaderIDs = []string{"minecraft", "java", "fabricloader", "fabric-loader", "quilt_loader", "mixinextras", "forge", "neoforge"}

// modMeta is what a mod's own metadata says to the server's loader. It is
// empty for a JAR that is no mod for it, or can't be read.
type modMeta struct {
	// ids are the others it goes by, and last its own ID.
	ids []string
	// requires are the mods a server can't start without beside it.
	requires []string
	nested   []modMeta
	// lwjgl says that it brings a library of LWJGL, which needs the rest of it
	// from the player's game.
	lwjgl bool
}

type dependencyOverrides map[string]func([]string) []string

// A modScan collects what the mods of a server have and require.
type modScan struct {
	sw        Software
	overrides dependencyOverrides
	limit     nestedLimit
	have      map[string]bool
	// required has a mod that requires each.
	required map[string]string
	// dormant are nested mods of Fabric and Quilt, which only load if
	// something requires them.
	dormant []modMeta
}

type nestedLimit struct {
	ctx     context.Context
	jars    int
	bytes   int64
	reached bool
}

// over reports whether nothing more is to be read.
func (l *nestedLimit) over() bool { return l.reached || l.ctx.Err() != nil }

func newModScan(ctx context.Context, sw Software, o dependencyOverrides) *modScan {
	s := &modScan{sw: sw, overrides: o, limit: nestedLimit{ctx: ctx, jars: maxNestedJars, bytes: maxNestedBytes}, have: map[string]bool{}, required: map[string]string{}}
	for _, id := range loaderIDs {
		s.have[id] = true
	}
	return s
}

// use adds a mod that the loader gets.
func (s *modScan) use(m modMeta) {
	s.require(m)
	s.offer(m)
	for again := true; again; {
		again = false
		for i, d := range s.dormant {
			if len(d.requires) > 0 && slices.ContainsFunc(d.ids, func(id string) bool { return s.required[id] != "" }) {
				s.require(d)
				s.dormant[i].requires, again = nil, true
			}
		}
	}
}

func (s *modScan) offer(m modMeta) {
	for _, id := range m.ids {
		s.have[id] = true
	}
	for _, n := range m.nested {
		if s.sw.Type == runtimev1.SoftwareFabric || s.sw.Type == runtimev1.SoftwareQuilt {
			s.dormant = append(s.dormant, n)
		} else {
			s.require(n)
		}
		s.offer(n)
	}
}

func (s *modScan) require(m modMeta) {
	if len(m.ids) == 0 {
		return
	}
	own, ids := m.ids[len(m.ids)-1], m.requires
	if change := s.overrides[own]; change != nil {
		ids = change(ids)
	}
	for _, id := range ids {
		s.required[id] = cmp.Or(s.required[id], own)
	}
}

func (s *modScan) missing() []string {
	var out []string
	for id := range s.required {
		if !s.have[id] {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// choose returns the candidates that offer what is missing, directly or for
// each other. Of several, all are chosen: the loader picks the version.
func (s *modScan) choose(candidates []candidate, chosen func(c candidate, id string)) []candidate {
	var out []candidate
	for {
		missing := s.missing()
		var next []candidate
		candidates = slices.DeleteFunc(candidates, func(c candidate) bool {
			i := slices.IndexFunc(c.meta.ids, func(id string) bool { return slices.Contains(missing, id) })
			if i < 0 {
				return false
			}
			chosen(c, c.meta.ids[i])
			next = append(next, c)
			return true
		})
		if len(next) == 0 {
			return out
		}
		for _, c := range next {
			s.use(c.meta)
			out = append(out, c)
		}
	}
}

// readMod reads the metadata of the mod in r.
func readMod(r io.ReaderAt, size int64, sw Software, left *nestedLimit) modMeta {
	return readJar(r, size, sw, 0, left)
}

func readJar(r io.ReaderAt, size int64, sw Software, depth int, left *nestedLimit) modMeta {
	if zipguard.CheckJar(r, size) != nil {
		return modMeta{}
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return modMeta{}
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	m, nested := readModFiles(files, sw)
	for name := range files {
		m.lwjgl = m.lwjgl || strings.HasPrefix(path.Base(name), "lwjgl") && path.Ext(name) == ".jar"
	}
	if depth == maxNestedDepth {
		return m
	}
	for _, name := range nested {
		f := files[name]
		if left.over() {
			return m
		}
		if f == nil || f.UncompressedSize64 > maxNestedJar {
			continue
		}
		if left.jars--; left.jars < 0 {
			left.reached = true
			return m
		}
		if inner := readNested(r, f, sw, depth+1, left); len(inner.ids) > 0 {
			m.nested = append(m.nested, inner)
		}
	}
	return m
}

// readNested reads a JAR inside the one in r: in place where it is stored
// without compression, else from a temporary copy.
func readNested(r io.ReaderAt, f *zip.File, sw Software, depth int, left *nestedLimit) modMeta {
	size := int64(f.UncompressedSize64)
	if f.Method == zip.Store && f.CompressedSize64 == f.UncompressedSize64 {
		if at, err := f.DataOffset(); err == nil {
			return readJar(io.NewSectionReader(r, at, size), size, sw, depth, left)
		}
	}
	if left.bytes -= size; left.bytes < 0 {
		left.reached = true
		return modMeta{}
	}
	src, err := f.Open()
	if err != nil {
		return modMeta{}
	}
	defer src.Close()
	tmp, err := os.CreateTemp("", "qumine-jar-*")
	if err != nil {
		return modMeta{}
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if n, err := io.Copy(tmp, io.LimitReader(src, size+1)); err != nil || n != size {
		return modMeta{}
	}
	return readJar(tmp, size, sw, depth, left)
}

func readOverrides(b []byte, sw runtimev1.SoftwareType) dependencyOverrides {
	out := dependencyOverrides{}
	if sw == runtimev1.SoftwareNeoForge {
		var f struct {
			Overrides map[string][]string `toml:"dependencyOverrides"`
		}
		if toml.Unmarshal(b, &f) != nil {
			return nil
		}
		for id, changes := range f.Overrides {
			out[id] = func(ids []string) []string {
				return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(changes, "-"+id) })
			}
		}
		return out
	}
	var f struct {
		Overrides map[string]map[string]json.RawMessage `json:"overrides"`
	}
	if json.Unmarshal(b, &f) != nil {
		return nil
	}
	for id, change := range f.Overrides {
		read := func(kind string) (ids []string, ok bool) {
			var m map[string]json.RawMessage
			raw, found := change[kind]
			if !found || json.Unmarshal(raw, &m) != nil {
				return nil, false
			}
			return slices.Collect(maps.Keys(m)), true
		}
		replaced, replace := read("depends")
		more, _ := read("+depends")
		fewer, _ := read("-depends")
		out[id] = func(ids []string) []string {
			if replace {
				ids = replaced
			}
			return slices.DeleteFunc(slices.Concat(ids, more), func(id string) bool { return slices.Contains(fewer, id) })
		}
	}
	return out
}

// readModFiles returns the metadata that the server's loader reads, and the
// names of the JARs nested in the mod.
func readModFiles(files map[string]*zip.File, sw Software) (modMeta, []string) {
	switch sw.Type {
	case runtimev1.SoftwareQuilt:
		if f := files["quilt.mod.json"]; f != nil {
			return quiltMeta(readSmall(f))
		}
		return fabricMeta(readSmall(files["fabric.mod.json"]))
	case runtimev1.SoftwareFabric:
		return fabricMeta(readSmall(files["fabric.mod.json"]))
	}
	f := files["META-INF/neoforge.mods.toml"]
	// NeoForge reads its own file since Minecraft 1.20.5, as it needs Java 21.
	if sw.Type == runtimev1.SoftwareForge || f == nil && (runtimev1.Software{Type: sw.Type, Version: sw.Version}).JavaMajor() < 21 {
		f = files["META-INF/mods.toml"]
	}
	var nested []string
	var jarJar struct {
		Jars []struct {
			Path string `json:"path"`
		} `json:"jars"`
	}
	if json.Unmarshal(readSmall(files["META-INF/jarjar/metadata.json"]), &jarJar) == nil {
		for _, j := range jarJar.Jars {
			nested = append(nested, path.Clean(j.Path))
		}
	}
	return forgeMeta(readSmall(f)), nested
}

func readSmall(f *zip.File) []byte {
	if f == nil || f.UncompressedSize64 > maxModMetaBytes {
		return nil
	}
	r, err := f.Open()
	if err != nil {
		return nil
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, maxModMetaBytes+1))
	if err != nil || len(b) > maxModMetaBytes {
		return nil
	}
	return bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
}

// https://wiki.fabricmc.net/documentation:fabric_mod_json_spec
func fabricMeta(b []byte) (modMeta, []string) {
	var f struct {
		ID          string                     `json:"id"`
		Environment string                     `json:"environment"`
		Provides    []string                   `json:"provides"`
		Depends     map[string]json.RawMessage `json:"depends"`
		Jars        []struct {
			File string `json:"file"`
		} `json:"jars"`
	}
	if json.Unmarshal(b, &f) != nil || f.ID == "" {
		return modMeta{}, nil
	}
	m := modMeta{ids: append(f.Provides, f.ID)}
	// The loader switches a client mod off on a server. What requires it is
	// satisfied, and it requires nothing.
	if f.Environment != "client" {
		m.requires = slices.Sorted(maps.Keys(f.Depends))
	}
	var nested []string
	for _, j := range f.Jars {
		nested = append(nested, j.File)
	}
	return m, nested
}

// https://github.com/QuiltMC/rfcs/blob/main/specification/0002-quilt.mod.json.md
func quiltMeta(b []byte) (modMeta, []string) {
	var f struct {
		Loader struct {
			ID       string            `json:"id"`
			Provides []json.RawMessage `json:"provides"`
			Depends  json.RawMessage   `json:"depends"`
			Jars     []string          `json:"jars"`
		} `json:"quilt_loader"`
		Minecraft struct {
			Environment string `json:"environment"`
		} `json:"minecraft"`
	}
	if json.Unmarshal(b, &f) != nil || f.Loader.ID == "" {
		return modMeta{}, nil
	}
	// A mod is named by its ID or by an object, both with an optional group.
	id := func(raw json.RawMessage) string {
		var o struct {
			ID       string          `json:"id"`
			Optional bool            `json:"optional"`
			Unless   json.RawMessage `json:"unless"`
		}
		if json.Unmarshal(raw, &o.ID) != nil && (json.Unmarshal(raw, &o) != nil || o.Optional || o.Unless != nil) {
			return ""
		}
		return o.ID[strings.LastIndex(o.ID, ":")+1:]
	}
	var m modMeta
	for _, raw := range f.Loader.Provides {
		if s := id(raw); s != "" {
			m.ids = append(m.ids, s)
		}
	}
	m.ids = append(m.ids, f.Loader.ID)
	if f.Minecraft.Environment != "client" && f.Minecraft.Environment != "client_only" {
		var depends []json.RawMessage
		if json.Unmarshal(f.Loader.Depends, &depends) != nil {
			depends = []json.RawMessage{f.Loader.Depends}
		}
		for _, raw := range depends {
			// An array offers alternatives, which id takes for none.
			if s := id(raw); s != "" {
				m.requires = append(m.requires, s)
			}
		}
	}
	return m, f.Loader.Jars
}

// https://docs.minecraftforge.net/en/latest/gettingstarted/modfiles/
// https://docs.neoforged.net/docs/gettingstarted/modfiles/
func forgeMeta(b []byte) modMeta {
	type dependency struct {
		ModID     string `toml:"modId"`
		Mandatory *bool  `toml:"mandatory"` // Forge
		Type      string `toml:"type"`      // NeoForge
		Side      string `toml:"side"`
	}
	var f struct {
		ClientSideOnly bool `toml:"clientSideOnly"`
		Mods           []struct {
			ModID string `toml:"modId"`
		} `toml:"mods"`
		Dependencies map[string][]dependency `toml:"dependencies"`
	}
	// Forge doesn't load a client-only mod on a server: it helps nobody.
	if toml.Unmarshal(b, &f) != nil || f.ClientSideOnly {
		return modMeta{}
	}
	var m modMeta
	for _, mod := range f.Mods {
		m.ids = append(m.ids, mod.ModID)
		for _, d := range f.Dependencies[mod.ModID] {
			required := d.Type == "" || strings.EqualFold(d.Type, "required")
			if d.Mandatory != nil && d.Type == "" {
				required = *d.Mandatory
			}
			if required && !strings.EqualFold(d.Side, "CLIENT") {
				m.requires = append(m.requires, d.ModID)
			}
		}
	}
	return m
}
