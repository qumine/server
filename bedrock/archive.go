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
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/qumine/server/zipguard"
)

const (
	maxArchives = 16
	maxPacks    = 32
	maxDownload = 256 << 20
	maxExpanded = 512 << 20
	maxEntries  = 32768
	maxJSON     = 1 << 20
)

type version [3]uint32

func (v *version) parse(s string) error {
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

func (v *version) UnmarshalJSON(b []byte) error {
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
		Version *version `json:"version"`
		Minimum *version `json:"min_engine_version"`
	} `json:"header"`
	Modules []struct {
		Type    string   `json:"type"`
		UUID    string   `json:"uuid"`
		Version *version `json:"version"`
	} `json:"modules"`
	Dependencies []dependency `json:"dependencies"`
}

type dependency struct {
	UUID    string   `json:"uuid"`
	Version *version `json:"version"`
	Module  string   `json:"module_name"`
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (p *Plan) addManifest(root *os.Root, dir string) error {
	if len(p.Packs) >= maxPacks {
		return fmt.Errorf("more than %d Bedrock packs", maxPacks)
	}
	data, err := root.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	var m manifest
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &m); err != nil {
		return fmt.Errorf("invalid manifest.json: %w", err)
	}
	h := m.Header
	if m.Format != 2 || h.Name == "" || h.Version == nil || h.Minimum == nil || len(m.Modules) == 0 {
		return errors.New("expected a format 2 manifest with name, version, min_engine_version and modules")
	}
	if slices.Compare(h.Minimum[:], p.engine[:]) > 0 {
		return fmt.Errorf("pack %s requires Bedrock %v, selected %v", h.UUID, *h.Minimum, p.engine)
	}
	register := func(s string) (string, error) {
		id := strings.ToLower(s)
		if !uuid.MatchString(id) || id == "00000000-0000-0000-0000-000000000000" || p.ids[id] {
			return "", fmt.Errorf("invalid or duplicate pack/module UUID %q", s)
		}
		p.ids[id] = true
		return id, nil
	}
	id, err := register(h.UUID)
	if err != nil {
		return err
	}
	var kind string
	for _, m := range m.Modules {
		if _, err := register(m.UUID); err != nil {
			return err
		}
		if m.Version == nil {
			return fmt.Errorf("module %s has no version", m.UUID)
		}
		if kind != "" && kind != m.Type {
			return fmt.Errorf("pack %s mixes module types", id)
		}
		kind = m.Type
	}
	var folder string
	switch kind {
	case "data":
		folder = "behavior_packs"
	case "resources":
		folder = "resource_packs"
	default:
		return fmt.Errorf("pack %s has unsupported module type %q, expected data or resources", id, kind)
	}
	p.Packs = append(p.Packs, Pack{ID: id, Version: *h.Version, Folder: folder, Dependencies: m.Dependencies, dir: filepath.Join(root.Name(), dir)})
	return nil
}

// The byte and entry budgets cover all input archives, including .mcpack
// files inside an .mcaddon. Only one level of nesting is supported.
func (p *Plan) extract(ctx context.Context, filename string) error {
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	return p.extractFile(ctx, f, false)
}

func (p *Plan) extractFile(ctx context.Context, f *os.File, nested bool) error {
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
	before := len(p.Packs)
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
		if err := p.addManifest(root, packDir); err != nil {
			return err
		}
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
	if len(p.Packs) == before {
		return errors.New("no Bedrock manifest.json in archive")
	}
	return nil
}

// unzip extracts z into root. It returns the directories that hold a
// manifest and the .mcpack files found.
func (p *Plan) unzip(ctx context.Context, z *zip.Reader, root *os.Root, nested bool) (packDirs, embedded []string, err error) {
	buf := make([]byte, 32<<10)
	seen := map[string]bool{}
	for _, entry := range z.File {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		p.entries++
		if p.entries > maxEntries || entry.UncompressedSize64 > uint64(maxExpanded-p.expanded) {
			return nil, nil, errors.New("Bedrock pack exceeds the extracted size or file limit")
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
		if err != nil || !filepath.IsLocal(dst) {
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
	return fs.ValidPath(name) && name != "." && utf8.ValidString(name) && len(name) <= 512 && !strings.ContainsAny(name, "\\:\x00\r\n")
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
