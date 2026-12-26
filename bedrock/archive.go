// Package bedrock verifies and activates world packs for Bedrock Dedicated Server.
package bedrock

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/zipguard"
)

const (
	maxPacks    = 32
	maxDownload = 256 << 20
	maxExpanded = 512 << 20
	maxEntries  = 32768
	maxJSON     = 1 << 20
)

var (
	errTooMany  = fmt.Errorf("more than %d Bedrock packs", maxPacks)
	errTooLarge = errors.New("Bedrock packs exceed the extracted size or file limit")
)

// Version is the three-part version of a pack or of the engine.
type Version [3]uint32

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

func (v *Version) parse(s string) error {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return errors.New("expected a three-part version")
	}
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 32)
		if err != nil {
			return fmt.Errorf("invalid version %q", s)
		}
		v[i] = uint32(n)
	}
	return nil
}

func (v *Version) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		return v.parse(s)
	}
	var parts []uint32
	if err := json.Unmarshal(b, &parts); err != nil || len(parts) != 3 {
		return errors.New("expected a three-part version")
	}
	copy(v[:], parts)
	return nil
}

type manifest struct {
	Format int `json:"format_version"`
	Header struct {
		UUID    string   `json:"uuid"`
		Name    string   `json:"name"`
		Version *Version `json:"version"`
		Minimum *Version `json:"min_engine_version"`
	} `json:"header"`
	Modules []struct {
		Type     string   `json:"type"`
		UUID     string   `json:"uuid"`
		Version  *Version `json:"version"`
		Language string   `json:"language"`
		Entry    string   `json:"entry"`
	} `json:"modules"`
	// A dependency names another pack or a script API. The versions of
	// script APIs can carry a suffix, such as 2.0.0-beta.
	Dependencies []struct {
		UUID    string          `json:"uuid"`
		Module  string          `json:"module_name"`
		Version json.RawMessage `json:"version"`
	} `json:"dependencies"`
}

// Dependency is another pack a pack needs.
type Dependency struct {
	UUID    string  `json:"uuid"`
	Version Version `json:"version"`
}

// ScriptAPI is a script module of the game a pack uses, such as
// @minecraft/server.
type ScriptAPI struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const nilUUID = "00000000-0000-0000-0000-000000000000"

func parseUUID(s string) (string, error) {
	id := strings.ToLower(s)
	if !uuid.MatchString(id) || id == nilUUID {
		return "", fmt.Errorf("invalid pack/module UUID %.64q", s)
	}
	return id, nil
}

func readManifest(root *os.Root, dir string) (*Pack, error) {
	data, err := root.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m manifest
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &m); err != nil {
		return nil, fmt.Errorf("invalid manifest.json: %w", err)
	}
	h := m.Header
	if m.Format != 2 && m.Format != 3 || h.Name == "" || h.Version == nil || h.Minimum == nil || len(m.Modules) == 0 {
		return nil, errors.New("expected a format 2 or 3 manifest with name, version, min_engine_version and modules")
	}
	id, err := parseUUID(h.UUID)
	if err != nil {
		return nil, err
	}
	p := &Pack{ID: id, Name: packName(root, dir, h.Name), Version: *h.Version, MinEngine: *h.Minimum, dir: filepath.Join(root.Name(), dir)}
	if err := p.addModules(root, dir, &m); err != nil {
		return nil, err
	}
	return p, p.addDependencies(&m)
}

// A behavior pack holds data, scripts or both, and a resource pack only
// resources.
func (p *Pack) addModules(root *os.Root, dir string, m *manifest) error {
	for _, mod := range m.Modules {
		id, err := parseUUID(mod.UUID)
		if err != nil {
			return err
		}
		if mod.Version == nil {
			return fmt.Errorf("module %s has no version", id)
		}
		p.Modules = append(p.Modules, id)
		folder := "behavior_packs"
		switch mod.Type {
		case "data":
		case "resources":
			folder = "resource_packs"
		case "script":
			if mod.Language != "" && !strings.EqualFold(mod.Language, "javascript") {
				return fmt.Errorf("pack %s has scripts in unsupported language %.64q, expected javascript", p.ID, mod.Language)
			}
			entry, err := filepath.Localize(mod.Entry)
			if err != nil || !validEntryName(mod.Entry) {
				return fmt.Errorf("pack %s has an invalid script entry %.128q", p.ID, mod.Entry)
			}
			if info, err := root.Stat(filepath.Join(dir, entry)); err != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("pack %s has no script file %.128q", p.ID, mod.Entry)
			}
			p.Scripts = true
		default:
			return fmt.Errorf("pack %s has unsupported module type %.64q, expected data, script or resources", p.ID, mod.Type)
		}
		if p.Folder != "" && p.Folder != folder {
			return fmt.Errorf("pack %s mixes resources with behavior modules", p.ID)
		}
		p.Folder = folder
	}
	return nil
}

func (p *Pack) addDependencies(m *manifest) error {
	for _, dep := range m.Dependencies {
		if dep.Module != "" {
			api := ScriptAPI{Name: dep.Module}
			if dep.UUID != "" || json.Unmarshal(dep.Version, &api.Version) != nil {
				return fmt.Errorf("pack %s has an invalid dependency on %.128q", p.ID, dep.Module)
			}
			// BDS starts without the scripts of a pack that needs an
			// experiment, and only its log says so.
			var v Version
			if err := v.parse(api.Version); err != nil {
				return fmt.Errorf("pack %s needs %.128s %.64q: only stable script APIs are supported, not beta versions", p.ID, api.Name, api.Version)
			}
			p.ScriptAPIs = append(p.ScriptAPIs, api)
			continue
		}
		id, err := parseUUID(dep.UUID)
		var v Version
		if err != nil || id == p.ID || dep.Version == nil || json.Unmarshal(dep.Version, &v) != nil {
			return fmt.Errorf("invalid dependency in pack %s", p.ID)
		}
		p.Dependencies = append(p.Dependencies, Dependency{UUID: id, Version: v})
	}
	return nil
}

// packName is the pack's name in English when the manifest has the usual
// placeholder.
func packName(root *os.Root, dir, name string) string {
	const placeholder = "pack.name"
	if name != placeholder {
		return name
	}
	data, err := datadir.ReadRegular(root, filepath.Join(dir, "texts", "en_US.lang"), maxJSON)
	if err != nil {
		return name
	}
	for line := range strings.Lines(strings.TrimPrefix(string(data), "\ufeff")) {
		if v, ok := strings.CutPrefix(line, placeholder+"="); ok {
			// A tab and "#" start a comment.
			v, _, _ = strings.Cut(v, "\t#")
			if v = strings.TrimSpace(v); v != "" {
				return v
			}
		}
	}
	return name
}

// The byte and entry budgets cover all input archives, including .mcpack
// files inside an .mcaddon. Only one level of nesting is supported.
type extraction struct {
	tmp      string
	packs    []Pack
	entries  int
	expanded int64
}

func (p *extraction) extract(ctx context.Context, filename string) error {
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	return p.extractFile(ctx, f, false)
}

func (p *extraction) extractFile(ctx context.Context, f *os.File, nested bool) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if err := zipguard.Check(f, info.Size(), maxEntries, 8<<20); err != nil {
		return err
	}
	z, err := zip.NewReader(f, info.Size())
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(p.tmp, "pack-")
	if err != nil {
		return err
	}
	// Constrain archive writes and nested reads to this extraction directory.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	before := len(p.packs)
	packDirs, embedded, err := p.unzip(ctx, z, root, nested)
	if err != nil {
		return err
	}
	if len(packDirs) > 0 && len(embedded) > 0 {
		return errors.New("archive mixes embedded .mcpack files and unpacked manifests")
	}
	for _, packDir := range packDirs {
		for _, other := range packDirs {
			if packDir != other && (other == "." || strings.HasPrefix(packDir, other+string(os.PathSeparator))) {
				return errors.New("one pack contains another manifest")
			}
		}
		if len(p.packs) >= maxPacks {
			return errTooMany
		}
		pack, err := readManifest(root, packDir)
		if err != nil {
			return err
		}
		p.packs = append(p.packs, *pack)
	}
	for _, child := range embedded {
		file, err := root.Open(child)
		if err != nil {
			return err
		}
		err = p.extractFile(ctx, file, true)
		file.Close()
		if err != nil {
			return err
		}
	}
	if len(p.packs) == before {
		return errors.New("no Bedrock manifest.json in archive")
	}
	return nil
}

// unzip extracts z into root. It returns the directories that hold a
// manifest and the .mcpack files found.
func (p *extraction) unzip(ctx context.Context, z *zip.Reader, root *os.Root, nested bool) (packDirs, embedded []string, err error) {
	buf := make([]byte, 32<<10)
	seen := map[string]bool{}
	for _, entry := range z.File {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		p.entries++
		if p.entries > maxEntries || entry.UncompressedSize64 > uint64(maxExpanded-p.expanded) {
			return nil, nil, errTooLarge
		}
		p.expanded += int64(entry.UncompressedSize64)
		name := strings.TrimSuffix(entry.Name, "/")
		key := strings.ToLower(name)
		if !validEntryName(name) || seen[key] {
			return nil, nil, fmt.Errorf("invalid or duplicate pack path %.128q", name)
		}
		seen[key] = true
		if entry.Mode().IsDir() {
			continue
		}
		if !entry.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("non-regular pack file %q", name)
		}
		dst, err := filepath.Localize(name)
		if err != nil {
			return nil, nil, fmt.Errorf("non-local pack path %.128q", name)
		}
		switch {
		case path.Base(name) == "manifest.json":
			if entry.UncompressedSize64 > maxJSON {
				return nil, nil, errors.New("oversized manifest.json")
			}
			packDirs = append(packDirs, filepath.Dir(dst))
			if len(packDirs) > maxPacks {
				return nil, nil, errors.New("too many pack manifests")
			}
		case strings.HasSuffix(key, ".mcpack"):
			if nested {
				return nil, nil, errors.New("nested .mcpack files are not supported inside a pack")
			}
			embedded = append(embedded, dst)
			if len(embedded) > maxPacks {
				return nil, nil, errors.New("too many embedded packs")
			}
		}
		if err := unzipFile(root, entry, dst, buf); err != nil {
			return nil, nil, fmt.Errorf("extracting %q: %w", name, err)
		}
	}
	return packDirs, embedded, nil
}

func validEntryName(name string) bool {
	return fs.ValidPath(name) && name != "." && len(name) <= 512 && !strings.ContainsAny(name, "\\:\x00\r\n")
}

func unzipFile(root *os.Root, entry *zip.File, dst string, buf []byte) error {
	r, err := entry.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	if err := root.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	out, err := root.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	n, err := io.CopyBuffer(struct{ io.Writer }{out}, io.LimitReader(r, int64(entry.UncompressedSize64)+1), buf)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err == nil && n != int64(entry.UncompressedSize64) {
		return zip.ErrFormat
	}
	return err
}
