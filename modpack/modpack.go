// Package modpack installs Modrinth packs and self-contained server ZIPs.
// It journals ownership in .qumine/modpack.json and only replaces or removes
// unchanged managed files. Overrides save an original before replacing it.
package modpack

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"slices"
	"sync"
	"syscall"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/modpack/mrpack"
)

const (
	// cacheDir is the modpack's own cache, relative to the data directory.
	// Backups leave cache/ out; addons prunes its own directory.
	cacheDir  = "cache/qumine/modpack"
	stateFile = "modpack.json"
	// replacedDir keeps the files overrides replaced, by pack.
	replacedDir = datadir.StateDir + "/modpack-replaced"
	// Server ZIPs bundle the mods that a Modrinth index lists remotely.
	maxPackBytes      = 1 << 30
	maxServerZipBytes = 2 << 30
	// parallel downloads.
	parallel = 4
)

type Software struct {
	Type    runtimev1.SoftwareType
	Version string
	// LoaderVersion is the exact release pin, including any build suffix.
	LoaderVersion string
	// ResolveLoader allows the upstream resolver to install exactly the
	// required loader. Prepared images and explicit pins remain strict.
	ResolveLoader bool
}

func (sw Software) key() string { return string(sw.Type) + " " + sw.Version }

// Error is a modpack that could not be installed. Reason is an agent/v1
// termination reason; Path, when set, is the file at fault.
type Error struct {
	Reason string
	Path   string
	Err    error
}

func (e *Error) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("modpack: %s: %v", e.Path, e.Err)
	}
	return "modpack: " + e.Err.Error()
}

func (e *Error) Unwrap() error { return e.Err }

func modpackError(reason, p string, format string, args ...any) *Error {
	return &Error{Reason: reason, Path: p, Err: fmt.Errorf(format, args...)}
}

type fileRec struct {
	Path   string    `json:"path"`
	SHA512 string    `json:"sha512"`
	Size   int64     `json:"size"`
	MTime  time.Time `json:"mtime"`
	URLs   []string  `json:"urls"`
}

// overrideRec is an override the runtime installed. Kept marks one
// changed by hand, which updates leave alone.
type overrideRec struct {
	Path   string    `json:"path"`
	SHA256 string    `json:"sha256"`
	Size   int64     `json:"size"`
	MTime  time.Time `json:"mtime"`
	Kept   bool      `json:"kept,omitempty"`
}

// replacedRec is a file an override replaced, saved under replacedDir.
type replacedRec struct {
	Path    string `json:"path"`
	SavedAs string `json:"savedAs"`
}

// state is .qumine/modpack.json. Pack is set last, once a pack was
// applied whole: an interrupted sync starts over and resumes.
type state struct {
	Pack          string        `json:"pack,omitempty"`
	Exclude       []string      `json:"exclude,omitempty"`
	Software      string        `json:"software,omitempty"`
	LoaderVersion string        `json:"loaderVersion,omitempty"`
	Name          string        `json:"name,omitempty"`
	VersionID     string        `json:"versionId,omitempty"`
	Files         []fileRec     `json:"files,omitempty"`
	Overrides     []overrideRec `json:"overrides,omitempty"`
	Replaced      []replacedRec `json:"replaced,omitempty"`
}

func (st *state) empty() bool { return st.Pack == "" && len(st.Files) == 0 && len(st.Overrides) == 0 }

type Syncer struct {
	Dir        *datadir.Dir
	Downloader fetch.Downloader
	Log        *slog.Logger
	// FreeBytes returns the volume's free bytes; nil asks the file system.
	FreeBytes func() int64
}

func (s *Syncer) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (s *Syncer) freeBytes() int64 {
	if s.FreeBytes != nil {
		return s.FreeBytes()
	}
	return datadir.FreeBytes(s.Dir.Path)
}

// Plan owns a verified, open pack until Close. Checking it never changes
// the live installation, the software marker, or the managed file list.
type Plan struct {
	Name          string `json:"name,omitempty"`
	VersionID     string `json:"versionId,omitempty"`
	LoaderVersion string `json:"loaderVersion,omitempty"`
	ServerFiles   int    `json:"serverFiles"`
	Overrides     int    `json:"overrides"`
	DownloadBytes int64  `json:"downloadBytes"`
	Cached        bool   `json:"cached,omitempty"`
	sw            Software
	sum           fetch.Checksum
	exclude       []string
	files         []mrpack.File
	overrides     []override
	archive       *os.File
	embedded      map[string]*zip.File // mod JARs supplied by a server ZIP
	identity      string
}

func (p *Plan) Close() {
	if p != nil && p.archive != nil {
		p.archive.Close()
		p.archive = nil
	}
}

// Check resolves the pack's manifest before the game or any pack files
// are installed. Without a volume it always checks the supplied archive.
func (s *Syncer) Check(ctx context.Context, spec *runtimev1.Modpack, sw Software, owned func(string) bool) (*Plan, error) {
	if spec == nil {
		return nil, nil
	}
	sum, err := fetch.ParseChecksum(spec.Checksum)
	if err != nil {
		return nil, &Error{Reason: agentv1.ReasonModpackInvalid, Err: err}
	}
	exclude := slices.Compact(slices.Sorted(slices.Values(spec.Exclude)))
	p := &Plan{sw: sw, sum: sum, exclude: exclude, identity: sum.String()}
	serverZip := spec.Format == runtimev1.ModpackServerZip
	if serverZip {
		if !sw.Type.ModLoader() || !runtimev1.ValidPin(sw.LoaderVersion) {
			return nil, modpackError(agentv1.ReasonModpackIncompatible, "", "server ZIPs need an exact loader version")
		}
		p.identity = "serverzip:v2:" + sw.LoaderVersion + ":" + sum.String()
	}
	if s.Dir != nil && !datadir.Exists(path.Join(s.Dir.Path, datadir.Restoring)) {
		var st state
		if err := s.Dir.LoadState(stateFile, &st); err != nil {
			return nil, err
		}
		if st.Pack == p.identity && st.Software == sw.key() && st.LoaderVersion != "" {
			if err := p.requireLoader(st.LoaderVersion); err != nil {
				return nil, err
			}
			if slices.Equal(st.Exclude, exclude) {
				for _, name := range slices.Concat(paths(st.Files, func(r fileRec) string { return r.Path }), paths(st.Overrides, func(r overrideRec) string { return r.Path })) {
					if owned != nil && owned(name) {
						return nil, modpackError(agentv1.ReasonAddonConflict, "", "%s is installed by the modpack; remove the addon or add an exclude", name)
					}
				}
				p.Name, p.VersionID, p.Cached = st.Name, st.VersionID, true
				p.ServerFiles, p.Overrides = len(st.Files), len(st.Overrides)
				if !serverZip || !s.needsArchive(st.Files) {
					return p, nil
				}
				// Reopen the archive for missing JARs only. This is still a
				// cached install, so deleted overrides must stay deleted.
			}
		}
	}
	// Keep the checked archive off the game volume. A bootstrap may
	// still need to populate it, and the first launch must see it empty.
	var name string
	if serverZip && spec.File != "" {
		name, err = importArchive(spec.File, sum)
	} else {
		limit := int64(maxPackBytes)
		if serverZip {
			limit = maxServerZipBytes
		}
		err = fetch.Retry(ctx, 3, func() error {
			var err error
			name, _, err = s.Downloader.FetchFile(ctx, spec.URL, os.TempDir(), sum, limit)
			return err
		})
	}
	if err != nil {
		return nil, downloadError(err, "")
	}
	defer os.Remove(name)
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	p.archive = f
	if err := p.read(ctx, serverZip, owned, s.log()); err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

func (p *Plan) read(ctx context.Context, serverZip bool, owned func(string) bool, log *slog.Logger) error {
	fi, err := p.archive.Stat()
	if err != nil {
		return err
	}
	if serverZip {
		return p.readServerZip(ctx, p.archive, fi.Size(), owned)
	}
	pack, err := mrpack.Open(p.archive, fi.Size())
	if err != nil {
		return &Error{Reason: agentv1.ReasonModpackInvalid, Err: err}
	}
	ix := pack.Index()
	if err := p.checkLoader(ix); err != nil {
		return err
	}
	exclude := p.exclude
	var files []mrpack.File
	for _, f := range ix.ServerFiles(exclude) {
		if mrpack.Reserved(f.Path) {
			log.Info("skipping a modpack file at a reserved path", "path", f.Path)
			continue
		}
		files = append(files, f)
	}
	var overrides []override
	at := map[string]int{}
	_ = pack.Overrides(func(rel string, zf *zip.File) error {
		switch {
		case mrpack.Excluded(rel, exclude):
		case mrpack.Reserved(rel):
			log.Info("skipping a modpack override at a reserved path", "path", rel)
		default:
			if i, ok := at[rel]; ok {
				overrides[i].f = zf // server-overrides/ wins
			} else {
				at[rel] = len(overrides)
				overrides = append(overrides, override{rel: rel, f: zf})
			}
		}
		return nil
	})
	for _, p := range slices.Concat(paths(files, func(f mrpack.File) string { return f.Path }), paths(overrides, func(o override) string { return o.rel })) {
		if owned != nil && owned(p) {
			return modpackError(agentv1.ReasonModpackConflict, p, "is installed by an addon; remove the addon or add an exclude")
		}
	}

	p.files, p.overrides = files, overrides
	p.Name, p.VersionID = ix.Name, ix.VersionID
	p.ServerFiles, p.Overrides = len(files), len(overrides)
	for _, f := range files {
		p.DownloadBytes += f.Size
	}
	return nil
}

// fastPath checks an applied pack's files by size and modification time,
// hashing only those that differ, and restores missing ones. Overrides
// are never restored.
func (s *Syncer) fastPath(ctx context.Context, st *state, p *Plan) error {
	root := s.Dir.Root()
	dirty := false
	for i, rec := range st.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		sum := sha512Sum(rec.SHA512)
		fi, err := root.Lstat(rec.Path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			s.log().Info("restoring a missing modpack file", "path", rec.Path)
			if err := s.stageFile(ctx, p, rec.Path, rec.URLs, sum, rec.Size); err != nil {
				return err
			}
			fi, err := s.install(rec.Path, sum, nil)
			if err != nil {
				return err
			}
			st.Files[i].Size, st.Files[i].MTime = fi.Size(), fi.ModTime()
			if err := s.Dir.SaveState(stateFile, st); err != nil {
				return err
			}
			continue
		case err != nil:
			return &Error{Reason: agentv1.ReasonModpackConflict, Path: rec.Path, Err: err}
		case !fi.Mode().IsRegular():
			return changedByHand(rec.Path)
		case fi.Size() == rec.Size && fi.ModTime().Equal(rec.MTime):
			continue
		}
		same, err := verify(root, rec.Path, sum)
		if err != nil {
			return err
		}
		if !same {
			return changedByHand(rec.Path)
		}
		st.Files[i].Size, st.Files[i].MTime = fi.Size(), fi.ModTime()
		dirty = true
	}
	if dirty {
		return s.Dir.SaveState(stateFile, st)
	}
	return nil
}

func changedByHand(p string) error {
	return modpackError(agentv1.ReasonModpackConflict, p, "changed since the runtime installed it; remove it or add an exclude")
}

// A server override wins when both override directories supply the same path.
type override struct {
	rel string
	f   *zip.File
}

// os.Root confines writes to the volume, but a relative link can still
// redirect a pack path into the world or agent state. Require real parents
// so paths used for ownership and cleanup identify the same destinations.
func (s *Syncer) checkDir(dir string) error {
	if dir == "." {
		return nil
	}
	if !fs.ValidPath(dir) {
		return modpackError(agentv1.ReasonModpackConflict, dir, "invalid pack directory")
	}
	if err := s.checkDir(path.Dir(dir)); err != nil {
		return err
	}
	fi, err := s.Dir.Root().Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &Error{Reason: agentv1.ReasonModpackConflict, Path: dir, Err: err}
	}
	if !fi.IsDir() {
		return modpackError(agentv1.ReasonModpackConflict, dir, "expected a directory without symbolic links")
	}
	return nil
}

// Check both the proposed files and the journal before making any changes.
// A dropped or missing file can also cause a removal or repair on this run.
func (s *Syncer) checkDestinations(st *state, p *Plan) error {
	if p == nil && st.empty() {
		return nil
	}
	if err := s.checkDir(cacheDir); err != nil {
		return err
	}
	check := func(name string) error {
		if mrpack.CheckPath(name) != nil || mrpack.Reserved(name) {
			return modpackError(agentv1.ReasonModpackConflict, name, "invalid managed path")
		}
		return s.checkDir(path.Dir(name))
	}
	for _, r := range st.Files {
		if err := check(r.Path); err != nil {
			return err
		}
	}
	for _, r := range st.Overrides {
		if err := check(r.Path); err != nil {
			return err
		}
	}
	if p == nil || p.Cached {
		return nil
	}
	for _, f := range p.files {
		if err := check(f.Path); err != nil {
			return err
		}
	}
	saveDir := p.saveDir()
	for _, o := range p.overrides {
		if err := check(o.rel); err != nil {
			return err
		}
		if err := s.checkDir(path.Join(saveDir, path.Dir(o.rel))); err != nil {
			return err
		}
	}
	return nil
}

func (p *Plan) saveDir() string { return path.Join(replacedDir, hex.EncodeToString(p.sum.Sum[:6])) }

// Apply commits the checked plan. A nil plan removes the previous pack.
func (s *Syncer) Apply(ctx context.Context, p *Plan) error {
	st := new(state)
	if err := s.Dir.LoadState(stateFile, st); err != nil {
		return err
	}
	if err := s.checkDestinations(st, p); err != nil {
		return err
	}
	if p == nil {
		if st.empty() {
			return nil
		}
		return s.uninstall(ctx, st)
	}
	if p.Cached {
		if st.Pack != p.identity || st.Software != p.sw.key() || st.LoaderVersion != p.sw.LoaderVersion || !slices.Equal(st.Exclude, p.exclude) {
			return modpackError(agentv1.ReasonModpackConflict, "", "the installed pack changed during preparation")
		}
		return s.fastPath(ctx, st, p)
	}
	if p.archive == nil {
		return errors.New("modpack plan is closed")
	}
	files, overrides := p.files, p.overrides
	exclude, sw := p.exclude, p.sw
	overrideBytes, err := s.checkSpace(st, files, overrides)
	if err != nil {
		return err
	}
	// Stage every override before replacing a mod. A corrupt ZIP entry
	// or a full volume must leave the old pack and its marker intact.
	type staged struct {
		rel, tmp string
		sum      []byte
	}
	entries := make([]staged, 0, len(overrides))
	var buf []byte
	if len(overrides) > 0 {
		buf = make([]byte, 32<<10)
	}
	defer func() {
		for _, e := range entries {
			_ = s.Dir.Root().Remove(e.tmp)
		}
	}()
	for _, o := range overrides {
		if err := ctx.Err(); err != nil {
			return err
		}
		tmp, digest, n, err := s.extract(o, overrideBytes, buf)
		if err != nil {
			return err
		}
		entries = append(entries, staged{o.rel, tmp, digest})
		overrideBytes -= n
	}
	if err := s.installFiles(ctx, st, p); err != nil {
		return err
	}
	saveDir := p.saveDir()
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		var changed bool
		err := s.Dir.Update(func() error {
			var err error
			changed, err = s.placeOverride(st, e.rel, e.tmp, e.sum, saveDir, buf)
			return err
		})
		if err != nil {
			return err
		}
		// Checkpoint each change before touching the next file. A pack
		// update can include thousands of already installed overrides.
		if changed {
			if err := s.checkpoint(st); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.removeDropped(ctx, st, files, overrides); err != nil {
		return err
	}

	st.Pack, st.Exclude, st.Software = p.identity, exclude, sw.key()
	st.Name, st.VersionID, st.LoaderVersion = p.Name, p.VersionID, sw.LoaderVersion
	if err := s.Dir.SaveState(stateFile, st); err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, f := range files {
		keep[sha512Sum(f.SHA512).FileName()] = true
	}
	s.pruneCache(keep)
	s.log().Info("modpack installed", "name", p.Name, "version", p.VersionID, "files", len(files), "overrides", len(overrides))
	return nil
}

func paths[T any](xs []T, fn func(T) string) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = fn(x)
	}
	return out
}

func (p *Plan) checkLoader(ix *mrpack.Index) error {
	sw := p.sw
	loader, version, err := ix.Loader()
	if err != nil {
		return &Error{Reason: agentv1.ReasonModpackIncompatible, Err: err}
	}
	if string(loader) != string(sw.Type) {
		return modpackError(agentv1.ReasonModpackIncompatible, "", "the pack is for %s, the server runs %s", loader, sw.Type)
	}
	if mc := ix.Dependencies["minecraft"]; mc != sw.Version {
		return modpackError(agentv1.ReasonModpackIncompatible, "", "the pack is for Minecraft %q, the server runs %q", mc, sw.Version)
	}
	return p.requireLoader(version)
}

func (p *Plan) requireLoader(version string) error {
	sw := p.sw
	if !runtimev1.ValidPin(version) || !sw.ResolveLoader && version != sw.LoaderVersion {
		return modpackError(agentv1.ReasonModpackIncompatible, "", "Minecraft %s pack requires %s loader %q, selected loader is %q", sw.Version, sw.Type, version, sw.LoaderVersion)
	}
	p.LoaderVersion, p.sw.LoaderVersion = version, version
	return nil
}

// checkSpace refuses a pack whose new bytes do not fit the volume's free
// space less 5%: files neither cached nor installed already, and every
// override as declared. It returns the overrides' declared total, which
// caps what applying them writes.
func (s *Syncer) checkSpace(st *state, files []mrpack.File, overrides []override) (int64, error) {
	installed := map[string]string{}
	for _, rec := range st.Files {
		installed[rec.Path] = rec.SHA512
	}
	var need, overrideBytes int64
	for _, f := range files {
		cached := path.Join(cacheDir, sha512Sum(f.SHA512).FileName())
		if installed[f.Path] == f.SHA512 || exists(s.Dir.Root(), cached) {
			continue
		}
		need += f.Size
	}
	for _, o := range overrides {
		overrideBytes += int64(min(o.f.UncompressedSize64, mrpack.MaxFileBytes+1))
	}
	need += overrideBytes
	if free := s.freeBytes(); need > free-free/20 {
		return 0, modpackError(agentv1.ReasonModpackInvalid, "", "the pack needs %d bytes, the volume has %d free (less 5%%)", need, free)
	}
	return overrideBytes, nil
}

// pending is one file of the index to install. replace is set when the
// destination is the runtime's own and must be unchanged at install.
type pending struct {
	f       mrpack.File
	sum     fetch.Checksum
	replace func() bool
}

func forDownloads(ctx context.Context, need []pending, fn func(pending) error) error {
	// Each content once, even at several paths.
	var fetches []pending
	seen := map[string]bool{}
	for _, in := range need {
		if !seen[in.f.SHA512] {
			seen[in.f.SHA512] = true
			fetches = append(fetches, in)
		}
	}
	errs := make([]error, len(fetches))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
admit:
	for i, in := range fetches {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			errs[i] = ctx.Err()
			break admit
		}
		wg.Go(func() {
			defer func() { <-sem }()
			errs[i] = fn(in)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return ctx.Err()
}

// CheckSources checks server-side file availability without downloading
// the whole pack twice. Run it in a volume-free upgrade Job. A normal
// startup uses its local files and only fetches missing content.
func (s *Syncer) CheckSources(ctx context.Context, p *Plan) error {
	_, err := s.CheckSourcesForAddons(ctx, p, nil)
	return err
}

// CheckSourcesForAddons also reports unchanged files that Apply will remove
// before addon installation. Check has already rejected any candidate pack
// entries at the requested addon paths.
func (s *Syncer) CheckSourcesForAddons(ctx context.Context, p *Plan, addonPath func(string) bool) (map[string]bool, error) {
	var st state
	if s.Dir != nil {
		if err := s.Dir.LoadState(stateFile, &st); err != nil {
			return nil, err
		}
		if err := s.checkDestinations(&st, p); err != nil {
			return nil, err
		}
	}
	if err := s.checkSources(ctx, p, &st); err != nil {
		return nil, err
	}
	if addonPath == nil || p != nil && p.Cached {
		return nil, nil
	}
	freed := map[string]bool{}
	for _, rec := range st.Files {
		if addonPath(rec.Path) && s.fileUnchanged(rec) {
			freed[rec.Path] = true
		}
	}
	for _, rec := range st.Overrides {
		if addonPath(rec.Path) && s.overrideUnchanged(rec, nil) {
			freed[rec.Path] = true
		}
	}
	return freed, nil
}

func (s *Syncer) checkSources(ctx context.Context, p *Plan, st *state) error {
	if p == nil || p.Cached {
		return nil
	}
	var need []pending
	if s.Dir == nil {
		for _, f := range p.files {
			need = append(need, pending{f: f})
		}
	} else {
		if _, err := s.checkSpace(st, p.files, p.overrides); err != nil {
			return err
		}
		var err error
		need, err = s.requiredFiles(st, p.files)
		if err != nil {
			return err
		}
	}
	if p.embedded != nil {
		// The archive check already streamed and verified these entries.
		return nil
	}
	return forDownloads(ctx, need, func(in pending) error {
		if s.Dir != nil {
			if ok, _ := verify(s.Dir.Root(), s.cachePath(in.sum), in.sum); ok {
				return nil
			}
		}
		var errs []error
		for _, u := range in.f.Downloads {
			err := s.Downloader.Available(ctx, u, in.f.Size)
			if err == nil {
				return nil
			}
			errs = append(errs, err)
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		return &Error{Reason: agentv1.ReasonModpackDownloadFailed, Path: in.f.Path, Err: fmt.Errorf("required file unavailable: %w", errors.Join(errs...))}
	})
}

// requiredFiles inspects destinations and records files already present
// in the caller's in-memory state. Both preflight and installation use it.
func (s *Syncer) requiredFiles(st *state, files []mrpack.File) ([]pending, error) {
	root := s.Dir.Root()
	oldFiles := map[string]fileRec{}
	for _, rec := range st.Files {
		oldFiles[rec.Path] = rec
	}
	oldOverrides := map[string]overrideRec{}
	for _, rec := range st.Overrides {
		oldOverrides[rec.Path] = rec
	}
	var need []pending
	var buf []byte
	for _, f := range files {
		sum := sha512Sum(f.SHA512)
		fi, err := root.Lstat(f.Path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			need = append(need, pending{f: f, sum: sum})
			continue
		case err != nil:
			return nil, &Error{Reason: agentv1.ReasonModpackConflict, Path: f.Path, Err: err}
		case !fi.Mode().IsRegular():
			return nil, modpackError(agentv1.ReasonModpackConflict, f.Path, "is not a regular file; remove it or add an exclude")
		}
		if buf == nil {
			buf = make([]byte, 32<<10)
		}
		same, err := verifyWithBuffer(root, f.Path, sum, buf)
		if err != nil {
			return nil, err
		}
		if same {
			// Already right: ours, or someone uploaded the same file.
			s.record(st, fileRec{Path: f.Path, SHA512: f.SHA512, Size: fi.Size(), MTime: fi.ModTime(), URLs: f.Downloads})
			continue
		}
		var unchanged func() bool
		if rec, ok := oldFiles[f.Path]; ok {
			unchanged = func() bool { return s.fileUnchanged(rec) }
		} else if rec, ok := oldOverrides[f.Path]; ok {
			unchanged = func() bool { return s.overrideUnchanged(rec, nil) }
		} else {
			return nil, modpackError(agentv1.ReasonModpackConflict, f.Path, "exists and was not installed by the runtime; remove it or add an exclude")
		}
		if !unchanged() {
			return nil, changedByHand(f.Path)
		}
		need = append(need, pending{f: f, sum: sum, replace: unchanged})
	}
	return need, nil
}

// A large install rewrites the state after each file. Omit indentation
// on those writes and keep the final, human-readable SaveState output.
func (s *Syncer) checkpoint(st *state) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return s.Dir.WriteFile(datadir.StateDir+"/"+stateFile, append(data, '\n'), 0o644)
}

func (s *Syncer) installFiles(ctx context.Context, st *state, p *Plan) error {
	need, err := s.requiredFiles(st, p.files)
	if err != nil {
		return err
	}
	if err := forDownloads(ctx, need, func(in pending) error {
		return s.stageFile(ctx, p, in.f.Path, in.f.Downloads, in.sum, in.f.Size)
	}); err != nil {
		return err
	}

	// Only now can we invalidate a successful install. A failed download
	// leaves the previous pack usable, including on an offline restart.
	st.Pack = ""
	if err := s.checkpoint(st); err != nil {
		return err
	}
	for _, in := range need {
		if err := ctx.Err(); err != nil {
			return err
		}
		fi, err := s.install(in.f.Path, in.sum, in.replace)
		if err != nil {
			return err
		}
		s.log().Info("installed modpack file", "path", in.f.Path)
		s.record(st, fileRec{Path: in.f.Path, SHA512: in.f.SHA512, Size: fi.Size(), MTime: fi.ModTime(), URLs: in.f.Downloads})
		if err := s.checkpoint(st); err != nil {
			return err
		}
	}
	return nil
}

// record makes rec the runtime's file at its path, also in place of an
// override.
func (s *Syncer) record(st *state, rec fileRec) {
	st.Overrides = slices.DeleteFunc(st.Overrides, func(o overrideRec) bool { return o.Path == rec.Path })
	if i := slices.IndexFunc(st.Files, func(f fileRec) bool { return f.Path == rec.Path }); i >= 0 {
		st.Files[i] = rec
	} else {
		st.Files = append(st.Files, rec)
	}
}

func (st *state) recordOverride(rec overrideRec) bool {
	before := len(st.Files)
	st.Files = slices.DeleteFunc(st.Files, func(f fileRec) bool { return f.Path == rec.Path })
	if i := slices.IndexFunc(st.Overrides, func(o overrideRec) bool { return o.Path == rec.Path }); i >= 0 {
		old := st.Overrides[i]
		if before == len(st.Files) && old.SHA256 == rec.SHA256 && old.Size == rec.Size &&
			old.MTime.Equal(rec.MTime) && old.Kept == rec.Kept {
			return false
		}
		st.Overrides[i] = rec
	} else {
		st.Overrides = append(st.Overrides, rec)
	}
	return true
}

// fileUnchanged reports whether rec's file still has the content the
// runtime installed: the same size and time, or else the same hash.
func (s *Syncer) fileUnchanged(rec fileRec) bool {
	fi, err := s.Dir.Root().Lstat(rec.Path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if fi.Size() == rec.Size && fi.ModTime().Equal(rec.MTime) {
		return true
	}
	same, err := verify(s.Dir.Root(), rec.Path, sha512Sum(rec.SHA512))
	return same && err == nil
}

// overrideUnchanged reports whether rec's file still has the content the
// runtime installed. A kept one does not, unless edited back.
func (s *Syncer) overrideUnchanged(rec overrideRec, buf []byte) bool {
	sum, err := fetch.ParseChecksum("sha256:" + rec.SHA256)
	if err != nil {
		return false
	}
	same, err := verifyWithBuffer(s.Dir.Root(), rec.Path, sum, buf)
	return same && err == nil
}

func (s *Syncer) cachePath(sum fetch.Checksum) string { return path.Join(cacheDir, sum.FileName()) }

func downloadError(err error, p string) error {
	// A checksum mismatch takes precedence across all attempted URLs.
	reason := agentv1.ReasonModpackDownloadFailed
	if _, ok := errors.AsType[*fetch.MismatchError](err); ok {
		reason = agentv1.ReasonModpackChecksumMismatch
	} else if errors.Is(err, fetch.ErrTooLarge) {
		reason = agentv1.ReasonModpackInvalid
	}
	return &Error{Reason: reason, Path: p, Err: err}
}

// stageFile verifies the cache before reading a bundled JAR or trying mirrors.
func (s *Syncer) stageFile(ctx context.Context, plan *Plan, p string, urls []string, sum fetch.Checksum, size int64) error {
	cached := s.cachePath(sum)
	root := s.Dir.Root()
	if err := s.checkDir(cacheDir); err != nil {
		return err
	}
	if ok, _ := verify(root, cached, sum); ok {
		return nil
	}
	_ = s.Dir.Update(func() error { return root.Remove(cached) })
	if zf := plan.embedded[p]; zf != nil {
		return s.stageJar(ctx, zf, sum)
	}
	var errs []error
	for _, u := range urls {
		var name string
		err := fetch.Retry(ctx, 3, func() error {
			f, n, err := s.Dir.CreateTemp(cacheDir, ".download-")
			if err != nil {
				return err
			}
			// Fetch takes 0 for no limit: an empty file gets one byte.
			if _, err := s.Downloader.FetchTo(ctx, u, f, sum, max(size, 1)); err != nil {
				_ = root.Remove(n)
				return err
			}
			name = n
			return nil
		})
		if err == nil {
			// Installed files are hard links of the cache.
			err = root.Chmod(name, 0o644)
			if err == nil {
				err = s.Dir.Update(func() error { return root.Rename(name, cached) })
			}
			if err != nil {
				_ = root.Remove(name)
				return err
			}
			s.log().Info("downloaded modpack file", "path", p, "url", fetch.Redact(u))
			return nil
		}
		errs = append(errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	err := errors.Join(errs...)
	if err == nil {
		err = errors.New("no download URL")
	}
	return downloadError(err, p)
}

// install puts the cached content at p and returns what it installed.
// The destination is checked again under the volume's lock: an absent
// one is created without replacing what appeared meanwhile, the
// runtime's own one replaced only while unchanged (nil: p was absent).
func (s *Syncer) install(p string, sum fetch.Checksum, unchanged func() bool) (fs.FileInfo, error) {
	root := s.Dir.Root()
	if err := s.checkDir(path.Dir(p)); err != nil {
		return nil, err
	}
	tmp, err := s.tempOf(s.cachePath(sum), p)
	if err != nil {
		return nil, fmt.Errorf("installing %s: %w", p, err)
	}
	defer func() { _ = root.Remove(tmp) }()
	var fi fs.FileInfo
	err = s.Dir.Update(func() error {
		if err := s.checkDir(path.Dir(p)); err != nil {
			return err
		}
		if err := s.place(tmp, p, unchanged, func() bool {
			ok, _ := verify(root, p, sum)
			return ok
		}); err != nil {
			return err
		}
		var err error
		fi, err = root.Lstat(p)
		return err
	})
	return fi, err
}

// place moves tmp to p under the volume's lock. same reports whether p
// already has the new content.
func (s *Syncer) place(tmp, p string, unchanged func() bool, same func() bool) error {
	root := s.Dir.Root()
	if unchanged != nil && exists(root, p) {
		if !unchanged() {
			return changedByHand(p)
		}
		return root.Rename(tmp, p)
	}
	err := root.Link(tmp, p)
	if err != nil && !errors.Is(err, fs.ErrExist) && !exists(root, p) {
		// A volume without hard links: the lock still keeps
		// file-manager writes out.
		err = root.Rename(tmp, p)
	}
	switch {
	case err == nil, same():
		return nil
	case exists(root, p):
		return modpackError(agentv1.ReasonModpackConflict, p, "appeared while the modpack was installed and was not installed by the runtime; remove it or add an exclude")
	}
	return fmt.Errorf("installing %s: %w", p, err)
}

func exists(root *os.Root, p string) bool {
	_, err := root.Lstat(p)
	return err == nil
}

// tempOf makes a new temporary file next to dst with src's content, a
// hard link where the volume has them, and returns its name. Both are
// relative to the data directory.
func (s *Syncer) tempOf(src, dst string) (string, error) {
	root := s.Dir.Root()
	f, name, err := s.Dir.CreateTemp(path.Dir(dst), ".modpack-")
	if err != nil {
		return "", err
	}
	f.Close()
	if err := root.Remove(name); err != nil {
		return "", err
	}
	if root.Link(src, name) == nil {
		return name, nil
	}
	in, err := root.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = root.Remove(name)
		return "", err
	}
	return name, nil
}

func (s *Syncer) placeOverride(st *state, rel, tmp string, sum []byte, saveDir string, buf []byte) (bool, error) {
	if err := s.checkDir(path.Dir(rel)); err != nil {
		return false, err
	}
	root := s.Dir.Root()
	sha := hex.EncodeToString(sum)
	recordNew := func() (bool, error) {
		fi, err := root.Lstat(rel)
		if err != nil {
			return false, err
		}
		return st.recordOverride(overrideRec{Path: rel, SHA256: sha, Size: fi.Size(), MTime: fi.ModTime()}), nil
	}
	fi, err := root.Lstat(rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := root.Link(tmp, rel); err != nil && !exists(root, rel) {
			err = root.Rename(tmp, rel)
			if err != nil {
				return false, fmt.Errorf("installing %s: %w", rel, err)
			}
		}
		s.log().Info("installed modpack override", "path", rel)
		return recordNew()
	case err != nil:
		return false, &Error{Reason: agentv1.ReasonModpackConflict, Path: rel, Err: err}
	case !fi.Mode().IsRegular():
		return false, modpackError(agentv1.ReasonModpackConflict, rel, "is not a regular file; remove it or add an exclude")
	}
	newSum := fetch.Checksum{Algorithm: "sha256", Sum: sum}
	if same, err := verifyWithBuffer(root, rel, newSum, buf); err != nil {
		return false, err
	} else if same {
		return recordNew()
	}
	if i := slices.IndexFunc(st.Overrides, func(o overrideRec) bool { return o.Path == rel }); i >= 0 {
		if !s.overrideUnchanged(st.Overrides[i], buf) {
			// Editing configuration is the norm: the user's file stays.
			s.log().Info("keeping a modpack override changed by hand", "path", rel)
			changed := !st.Overrides[i].Kept
			st.Overrides[i].Kept = true
			return changed, nil
		}
		if err := root.Rename(tmp, rel); err != nil {
			return false, err
		}
		s.log().Info("updated modpack override", "path", rel)
		return recordNew()
	}
	if i := slices.IndexFunc(st.Files, func(f fileRec) bool { return f.Path == rel }); i >= 0 {
		if !s.fileUnchanged(st.Files[i]) {
			return false, changedByHand(rel)
		}
		if err := root.Rename(tmp, rel); err != nil {
			return false, err
		}
		return recordNew()
	}
	// Not the runtime's, such as a configuration a mod wrote on an
	// earlier start: replaced, after a copy is put aside.
	saved := path.Join(saveDir, rel)
	if err := s.checkDir(path.Dir(saved)); err != nil {
		return false, err
	}
	if err := root.MkdirAll(path.Dir(saved), 0o755); err != nil {
		return false, err
	}
	if err := root.Rename(rel, saved); err != nil {
		return false, fmt.Errorf("saving %s: %w", rel, err)
	}
	if err := root.Rename(tmp, rel); err != nil {
		return false, fmt.Errorf("installing %s: %w", rel, err)
	}
	s.log().Info("replaced a file with a modpack override, keeping a copy", "path", rel, "savedAs", saved)
	st.Replaced = slices.DeleteFunc(st.Replaced, func(r replacedRec) bool { return r.Path == rel && r.SavedAs == saved })
	st.Replaced = append(st.Replaced, replacedRec{Path: rel, SavedAs: saved})
	return recordNew()
}

// extract writes an override into a temporary file next to its
// destination, failing once it would write more than limit bytes, and
// returns its name, SHA-256 and size.
func (s *Syncer) extract(o override, limit int64, buf []byte) (string, []byte, int64, error) {
	invalid := func(err error) error { return &Error{Reason: agentv1.ReasonModpackInvalid, Path: o.rel, Err: err} }
	rc, err := o.f.Open()
	if err != nil {
		return "", nil, 0, invalid(err)
	}
	defer rc.Close()
	if err := s.checkDir(path.Dir(o.rel)); err != nil {
		return "", nil, 0, err
	}
	out, name, err := s.Dir.CreateTemp(path.Dir(o.rel), ".modpack-")
	if err != nil {
		return "", nil, 0, fmt.Errorf("installing %s: %w", o.rel, err)
	}
	h := sha256.New()
	n, err := io.CopyBuffer(io.MultiWriter(out, h), io.LimitReader(rc, max(limit, 0)+1), buf)
	if err == nil {
		err = out.Chmod(0o644)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	switch {
	case err == nil && n > limit:
		err = invalid(errors.New("the overrides are larger than the pack declares"))
	case errors.Is(err, zip.ErrFormat), errors.Is(err, zip.ErrChecksum), errors.Is(err, zip.ErrAlgorithm):
		err = invalid(err)
	}
	if err != nil {
		_ = s.Dir.Root().Remove(name)
		return "", nil, n, err
	}
	return name, h.Sum(nil), n, nil
}

// removeDropped removes what the runtime installed that the pack no
// longer has, when unchanged, and the folders that leaves empty.
func (s *Syncer) removeDropped(ctx context.Context, st *state, files []mrpack.File, overrides []override) error {
	keep := map[string]bool{}
	for _, f := range files {
		keep[f.Path] = true
	}
	for _, o := range overrides {
		keep[o.rel] = true
	}
	return s.remove(ctx, st, keep)
}

func (s *Syncer) uninstall(ctx context.Context, st *state) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// An interrupted removal must not look like a complete cached install.
	if st.Pack != "" {
		st.Pack = ""
		if err := s.checkpoint(st); err != nil {
			return err
		}
	}
	if err := s.remove(ctx, st, nil); err != nil {
		return err
	}
	*st = state{Replaced: st.Replaced}
	if err := s.Dir.SaveState(stateFile, st); err != nil {
		return err
	}
	s.pruneCache(nil)
	s.log().Info("modpack uninstalled")
	return nil
}

// remove removes the recorded files keep lacks, one at a time, dropping
// each from the state once done: a failure is retried by the next sync.
func (s *Syncer) remove(ctx context.Context, st *state, keep map[string]bool) error {
	for _, rec := range slices.Clone(st.Files) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if keep[rec.Path] {
			continue
		}
		if err := s.removeIfUnchanged(rec.Path, func() bool { return s.fileUnchanged(rec) }); err != nil {
			return err
		}
		st.Files = slices.DeleteFunc(st.Files, func(f fileRec) bool { return f.Path == rec.Path })
		if err := s.checkpoint(st); err != nil {
			return err
		}
	}
	var buf []byte
	for _, rec := range slices.Clone(st.Overrides) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if keep[rec.Path] {
			continue
		}
		if buf == nil {
			buf = make([]byte, 32<<10)
		}
		if err := s.removeIfUnchanged(rec.Path, func() bool { return s.overrideUnchanged(rec, buf) }); err != nil {
			return err
		}
		st.Overrides = slices.DeleteFunc(st.Overrides, func(o overrideRec) bool { return o.Path == rec.Path })
		if err := s.checkpoint(st); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *Syncer) removeIfUnchanged(p string, unchanged func() bool) error {
	return s.Dir.Update(func() error {
		if err := s.checkDir(path.Dir(p)); err != nil {
			return err
		}
		root := s.Dir.Root()
		if !exists(root, p) {
			return nil
		}
		if !unchanged() {
			s.log().Info("keeping a dropped modpack file, it was changed by hand", "path", p)
			return nil
		}
		if err := root.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("removing %s: %w", p, err)
		}
		s.log().Info("uninstalled modpack file", "path", p)
		// Folders left empty go too; a full one stops the walk.
		for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
			if root.Remove(dir) != nil {
				break
			}
		}
		return nil
	})
}

// pruneCache removes cached files the pack does not use, and stale
// temporary downloads.
func (s *Syncer) pruneCache(keep map[string]bool) {
	_ = s.Dir.Update(func() error {
		if err := s.checkDir(cacheDir); err != nil {
			return err
		}
		entries, err := fs.ReadDir(s.Dir.Root().FS(), cacheDir)
		if err != nil {
			return nil
		}
		for _, e := range entries {
			if !keep[e.Name()] {
				_ = s.Dir.Root().RemoveAll(path.Join(cacheDir, e.Name()))
			}
		}
		return nil
	})
}

func sha512Sum(hexSum string) fetch.Checksum {
	sum, _ := hex.DecodeString(hexSum)
	return fetch.Checksum{Algorithm: "sha512", Sum: sum}
}

// verify reports whether the regular file p, relative to root, has the
// checksum. The open does not block, so a FIFO is refused instead of
// waiting for a writer. Tests count its calls.
var verify = func(root *os.Root, p string, sum fetch.Checksum) (bool, error) {
	return verifyWithBuffer(root, p, sum, nil)
}

func verifyWithBuffer(root *os.Root, p string, sum fetch.Checksum, buf []byte) (bool, error) {
	f, err := root.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return false, err
	}
	h := sum.New()
	if _, err := io.CopyBuffer(h, struct{ io.Reader }{f}, buf); err != nil {
		return false, err
	}
	return sum.Matches(h.Sum(nil)), nil
}

// Ownership queries need only paths. Apply still decodes the full state
// before making any changes to the installation.
type pathRecord struct {
	Path string `json:"path"`
}

// IndexPaths returns the paths, relative to the data directory, of the
// files of the modpack's index the runtime installed in d, as its state
// records them; overrides are not among them. It only reads; without a
// state file there are none.
func IndexPaths(d *datadir.Dir) ([]string, error) {
	var st struct {
		Files []pathRecord `json:"files"`
	}
	if err := d.LoadState(stateFile, &st); err != nil {
		return nil, err
	}
	return paths(st.Files, func(f pathRecord) string { return f.Path }), nil
}

// Owns includes overrides as well as index files. Addons must not overwrite
// either, while managed configuration may replace an override.
func Owns(d *datadir.Dir) (func(string) bool, error) {
	var st struct {
		Files     []pathRecord `json:"files"`
		Overrides []pathRecord `json:"overrides"`
	}
	if err := d.LoadState(stateFile, &st); err != nil {
		return nil, err
	}
	owned := make(map[string]bool, len(st.Files)+len(st.Overrides))
	for _, f := range st.Files {
		owned[f.Path] = true
	}
	for _, f := range st.Overrides {
		owned[f.Path] = true
	}
	return func(p string) bool { return owned[p] }, nil
}
