package bedrock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
)

// Only the original verified archives and the world activation lists are
// persistent. BDS reads unpacked files from its private installation. World
// backups therefore carry the exact bytes, including for an offline restore.
const stateFile = "bedrock-packs.json"

type Pack struct {
	ID           string       `json:"pack_id"`
	Version      version      `json:"version"`
	Folder       string       `json:"folder"`
	Dependencies []dependency `json:"dependencies,omitempty"`
	dir          string
}

type state struct {
	Checksums []string `json:"checksums"`
	Packs     []Pack   `json:"packs"`
}

type Plan struct {
	state
	CacheHits int `json:"cacheHits"`
	tmp       string
	ids       map[string]bool
	engine    version
	entries   int
	expanded  int64
	downloads map[string]string
}

func (p *Plan) Close() {
	if p != nil && p.tmp != "" {
		os.RemoveAll(p.tmp)
		p.tmp = ""
	}
}

// Check validates every archive and its dependencies before modifying the
// volume. Pass nil for d when running the pre-upgrade Job.
func Check(ctx context.Context, d *datadir.Dir, dl *fetch.Downloader, game string, spec []runtimev1.BedrockPack) (*Plan, error) {
	if len(spec) == 0 {
		return nil, nil
	}
	if len(spec) > maxArchives {
		return nil, errors.New("too many Bedrock archives")
	}
	p := &Plan{ids: map[string]bool{}, downloads: map[string]string{}}
	parts := strings.Split(game, ".")
	if len(parts) < 3 {
		return nil, fmt.Errorf("invalid Bedrock version %q", game)
	}
	if err := p.engine.parse(strings.Join(parts[:3], ".")); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "qumine-bedrock-")
	if err != nil {
		return nil, err
	}
	p.tmp = tmp
	ok := false
	defer func() {
		if !ok {
			p.Close()
		}
	}()
	remaining := int64(maxDownload)
	for i, src := range spec {
		sum, err := fetch.ParseChecksum(src.Checksum)
		if err != nil {
			return nil, err
		}
		if remaining <= 0 {
			return nil, errors.New("Bedrock pack downloads exceed 256 MiB")
		}
		file := filepath.Join(tmp, sum.FileName())
		n, hit, err := cached(d, file, sum, remaining)
		if err != nil {
			return nil, err
		}
		if hit {
			p.CacheHits++
		} else {
			file, n, err = dl.FetchFile(ctx, src.URL, tmp, sum, remaining)
			if err != nil {
				return nil, fmt.Errorf("Bedrock archive %d: %w", i+1, err)
			}
			p.downloads[sum.String()] = file
		}
		remaining -= n
		if err := p.extract(ctx, file); err != nil {
			return nil, fmt.Errorf("Bedrock archive %d: %w", i+1, err)
		}
		p.Checksums = append(p.Checksums, sum.String())
	}
	for _, pack := range p.Packs {
		for _, dep := range pack.Dependencies {
			id := strings.ToLower(dep.UUID)
			if dep.Module != "" || dep.Version == nil || !uuid.MatchString(id) || id == pack.ID {
				return nil, fmt.Errorf("invalid or unsupported dependency in pack %s", pack.ID)
			}
			if !slices.ContainsFunc(p.Packs, func(other Pack) bool { return other.ID == id && other.Version == *dep.Version }) {
				return nil, fmt.Errorf("pack %s requires %s version %v in bedrockPacks", pack.ID, id, *dep.Version)
			}
		}
	}
	ok = true
	return p, nil
}

func cachePath(sum fetch.Checksum) string {
	return filepath.Join(datadir.StateDir, "bedrock-"+sum.FileName())
}

// Never unzip directly from a writable world. Verify a private copy even
// when the index and checksum haven't changed.
func cached(d *datadir.Dir, dst string, sum fetch.Checksum, maxBytes int64) (int64, bool, error) {
	if d == nil {
		return 0, false, nil
	}
	name := cachePath(sum)
	fi, err := d.Root().Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if !fi.Mode().IsRegular() {
		return 0, false, fmt.Errorf("%s is not a regular file", name)
	}
	if fi.Size() > maxBytes {
		return 0, false, nil
	}
	f, err := d.Root().Open(name)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return 0, false, err
	}
	h := sum.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(f, maxBytes+1))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, false, err
	}
	if n > maxBytes || !sum.Matches(h.Sum(nil)) {
		return 0, false, os.Remove(dst)
	}
	return n, true, nil
}

func saveArchive(d *datadir.Dir, name string, sum fetch.Checksum) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	out, tmp, err := d.CreateTemp(datadir.StateDir, ".bedrock-")
	if err != nil {
		return err
	}
	defer func() { _ = d.Root().Remove(tmp) }()
	_, err = io.Copy(out, f)
	if err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return d.Root().Rename(tmp, cachePath(sum))
}

type activation struct {
	ID      string  `json:"pack_id"`
	Version version `json:"version"`
}

type edit struct {
	path          string
	before, after []byte
}

const world = "worlds/" + datadir.LevelName

// Preserve unrelated entries and their extra fields. The agent may remove
// only activations it wrote, and may never claim an existing manual pack.
func activationEdit(d *datadir.Dir, folder string, old, next []Pack) (edit, error) {
	rel := world + "/world_" + folder + ".json"
	owned := map[string]version{}
	desired := map[string]version{}
	for _, pack := range old {
		if pack.Folder == folder {
			owned[pack.ID] = pack.Version
		}
	}
	for _, pack := range next {
		if pack.Folder == folder {
			desired[pack.ID] = pack.Version
		}
	}
	if len(owned)+len(desired) == 0 {
		return edit{}, nil
	}
	if err := realDirs(d.Root(), "worlds", world, world+"/"+folder); err != nil {
		return edit{}, err
	}
	if len(desired) > 0 {
		if err := checkLocal(d.Root(), folder, desired); err != nil {
			return edit{}, err
		}
	}
	before, existing, err := readActivations(d.Root(), rel)
	if err != nil {
		return edit{}, err
	}
	entries := []json.RawMessage{}
	unchanged := map[string]json.RawMessage{}
	for _, raw := range existing {
		var a activation
		if err := json.Unmarshal(raw, &a); err != nil || !uuid.MatchString(strings.ToLower(a.ID)) {
			return edit{}, fmt.Errorf("invalid activation in %s", rel)
		}
		id := strings.ToLower(a.ID)
		if v, ok := owned[id]; ok {
			if v != a.Version || unchanged[id] != nil {
				return edit{}, fmt.Errorf("the activation for %s in %s was edited", id, rel)
			}
			unchanged[id] = raw
			continue
		}
		if _, ok := desired[id]; ok {
			return edit{}, fmt.Errorf("pack %s is already managed outside QuMine in %s", id, rel)
		}
		entries = append(entries, raw)
	}
	for _, pack := range next {
		if pack.Folder != folder {
			continue
		}
		if raw := unchanged[pack.ID]; raw != nil && owned[pack.ID] == pack.Version {
			entries = append(entries, raw)
			continue
		}
		a, _ := json.Marshal(activation{ID: pack.ID, Version: pack.Version})
		entries = append(entries, a)
	}
	after, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return edit{}, err
	}
	after = append(after, '\n')
	if len(after) > maxJSON {
		return edit{}, fmt.Errorf("pack list in %s would exceed %d bytes", rel, maxJSON)
	}
	if bytes.Equal(before, after) {
		return edit{}, nil
	}
	return edit{path: rel, before: before, after: after}, nil
}

// readActivations returns the file's bytes and its entries, none without a file.
func readActivations(root *os.Root, rel string) ([]byte, []json.RawMessage, error) {
	info, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxJSON {
		return nil, nil, fmt.Errorf("invalid activation file %s", rel)
	}
	data, err := root.ReadFile(rel)
	if err != nil {
		return nil, nil, err
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &entries); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", rel, err)
	}
	return data, entries, nil
}

func checkLocal(root *os.Root, folder string, desired map[string]version) error {
	dir := world + "/" + folder
	entries, err := fs.ReadDir(root.FS(), dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := dir + "/" + entry.Name() + "/manifest.json"
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > maxJSON {
			return fmt.Errorf("invalid local pack manifest %s", name)
		}
		b, err := root.ReadFile(name)
		if err != nil {
			return err
		}
		var h struct{ Header struct{ UUID string } }
		if err = json.Unmarshal(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")), &h); err != nil {
			return fmt.Errorf("reading %s: %w", name, err)
		}
		if _, ok := desired[strings.ToLower(h.Header.UUID)]; ok {
			return fmt.Errorf("pack %s already exists in %s", h.Header.UUID, name)
		}
	}
	return nil
}

func realDirs(root *os.Root, paths ...string) error {
	for _, name := range paths {
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("expected a directory at %s", name)
		}
	}
	return nil
}

// CheckWorld verifies that activating both lists preserves manual packs.
func (p *Plan) CheckWorld(d *datadir.Dir) error {
	_, _, _, err := p.changes(d)
	return err
}

func (p *Plan) changes(d *datadir.Dir) (old, next state, edits []edit, err error) {

	if err := d.LoadState(stateFile, &old); err != nil {
		return old, next, nil, err
	}
	if p != nil {
		next = p.state
	}
	if len(old.Packs)+len(next.Packs) == 0 {
		return old, next, nil, nil
	}

	for _, folder := range []string{"resource_packs", "behavior_packs"} {
		e, err := activationEdit(d, folder, old.Packs, next.Packs)
		if err != nil {
			return old, next, nil, err
		}
		if e.path != "" {
			edits = append(edits, e)
		}
	}
	return old, next, edits, nil
}

// Apply leaves unmanaged world directories alone. A nil plan removes only
// previously managed packs. Validate both lists before writing either.
func (p *Plan) Apply(d *datadir.Dir, work string) error {
	old, next, edits, err := p.changes(d)
	if err != nil {
		return err
	}
	for _, pack := range next.Packs {
		dst := filepath.Join(work, pack.Folder, "qumine-"+pack.ID)
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("pack %s conflicts with bundled content", pack.ID)
		}
		if err := os.Rename(pack.dir, dst); err != nil {
			return err
		}
	}
	for _, hash := range next.Checksums {
		if name := p.downloads[hash]; name != "" {
			sum, _ := fetch.ParseChecksum(hash)
			if err := saveArchive(d, name, sum); err != nil {
				return err
			}
		}
	}
	if len(edits) == 0 && slices.Equal(old.Checksums, next.Checksums) {
		return nil
	}
	if err := d.Root().MkdirAll(world, 0755); err != nil {
		return err
	}
	rollback := func(applied []edit, err error) error {
		for _, e := range applied {
			if e.before == nil {
				err = errors.Join(err, d.Root().Remove(e.path))
			} else {
				err = errors.Join(err, d.WriteFile(e.path, e.before, 0644))
			}
		}
		return err
	}
	for i, e := range edits {
		if err := d.WriteFile(e.path, e.after, 0644); err != nil {
			return rollback(edits[:i], err)
		}
	}
	if err := d.SaveState(stateFile, next); err != nil {
		return rollback(edits, err)
	}
	for _, hash := range old.Checksums {
		if sum, err := fetch.ParseChecksum(hash); err == nil && !slices.Contains(next.Checksums, hash) {
			_ = d.Root().Remove(cachePath(sum))
		}
	}
	return nil
}
