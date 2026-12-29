package modpack

import (
	"archive/zip"
	"bytes"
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
	// A mod's nested JARs are read for the IDs they provide, up to these
	// limits. IDs beyond them count as missing, which at worst adds a mod.
	maxNestedDepth = 4
	maxNestedJars  = 512
	maxNestedBytes = 256 << 20
)

// loaderIDs are what mods call the loaders and what comes with them.
var loaderIDs = []string{"fabricloader", "fabric-loader", "quilt_loader", "mixinextras", "forge", "neoforge"}

// modMeta is what a mod's own metadata says to the server's loader. It is
// empty for a JAR that is no mod for it, or can't be read.
type modMeta struct {
	// ids are its own ID and the others it goes by.
	ids []string
	// provides are ids and those of the mods nested in it.
	provides []string
	// requires are the mods a server can't start without beside it.
	requires []string
}

// readMod reads the metadata of the mod in r.
func readMod(r io.ReaderAt, size int64, sw Software) modMeta {
	left := nestedLimit{jars: maxNestedJars, bytes: maxNestedBytes}
	return readJar(r, size, sw, 0, &left)
}

type nestedLimit struct {
	jars  int
	bytes int64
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
	m.provides = slices.Clone(m.ids)
	if depth == maxNestedDepth {
		return m
	}
	for _, name := range nested {
		f := files[name]
		if f == nil || left.jars == 0 || f.UncompressedSize64 > uint64(left.bytes) {
			continue
		}
		left.jars--
		left.bytes -= int64(f.UncompressedSize64)
		inner := readNested(r, f, sw, depth+1, left)
		m.provides = append(m.provides, inner.provides...)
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
	m := modMeta{ids: []string{f.Loader.ID}}
	for _, raw := range f.Loader.Provides {
		if s := id(raw); s != "" {
			m.ids = append(m.ids, s)
		}
	}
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
