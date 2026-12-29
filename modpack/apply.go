package modpack

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/fetch"
	"github.com/qumine/server/modpack/mrpack"
)

// Apply commits the checked plan. A nil plan removes the previous pack.
func (s *Syncer) Apply(ctx context.Context, p *Plan) error {
	st := new(state)
	if err := s.Dir.LoadState(stateFile, st); err != nil {
		return err
	}
	if err := s.checkDestinations(st, p); err != nil {
		return err
	}
	if err := s.removeLeftovers(st, p); err != nil {
		return err
	}
	if p == nil {
		if st.empty() {
			return nil
		}
		return s.uninstall(ctx, st)
	}
	if p.cached {
		if st.Pack != p.identity || st.Software != p.sw.key() || st.LoaderVersion != p.sw.LoaderVersion || !slices.Equal(st.Exclude, p.exclude) {
			return modpackError(agentv1.ReasonModpackConflict, "", "the installed pack changed during preparation")
		}
		return s.fastPath(ctx, st, p)
	}
	overrides := p.overrides
	overrideBytes, spare, err := s.checkSpace(st, p.files, overrides)
	if err != nil {
		return err
	}
	p.spare = spare
	// With only mods, installFiles records this before staging any.
	st.Staging = p.dirs()
	if len(overrides) > 0 {
		if err := s.checkpoint(st); err != nil {
			return err
		}
	}
	// Stage every override before replacing a mod. A corrupt ZIP entry
	// or a full volume must leave the old pack and its marker intact.
	staged, err := s.stageOverrides(ctx, overrides, overrideBytes)
	defer func() {
		for _, o := range staged {
			_ = s.Dir.Root().Remove(o.tmp)
		}
	}()
	if err != nil {
		return err
	}
	if err := s.installFiles(ctx, st, p, staged); err != nil {
		return err
	}
	if err := s.placeOverrides(ctx, st, staged, p.saveDir()); err != nil {
		return err
	}
	files := p.files // with the mods installFiles added
	if err := s.removeDropped(ctx, st, files, overrides); err != nil {
		return err
	}

	st.Completed = true
	st.Pack, st.Exclude, st.Software = p.identity, p.exclude, p.sw.key()
	st.Name, st.VersionID, st.LoaderVersion = p.Name, p.VersionID, p.sw.LoaderVersion
	st.Staging = nil
	if err := s.Dir.SaveState(stateFile, st); err != nil {
		return err
	}
	s.pruneCache(cacheNames(st))
	s.log().Info("modpack installed", "name", p.Name, "version", p.VersionID, "files", len(files), "overrides", len(overrides))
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
		if err := s.Dir.SaveState(stateFile, st); err != nil {
			return err
		}
	}
	if p.complete {
		return s.completeInstalled(ctx, st, p)
	}
	return nil
}

// cacheNames are the cached files that st's need.
func cacheNames(st *state) map[string]bool {
	keep := map[string]bool{}
	for _, f := range st.Files {
		keep[sha512Sum(f.SHA512).FileName()] = true
	}
	return keep
}

func changedByHand(p string) error {
	return modpackError(agentv1.ReasonModpackConflict, p, "changed since the runtime installed it; remove it or add an exclude")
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
	if p == nil || p.cached {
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

// checkSpace refuses a pack whose new bytes do not fit the volume's free
// space less 5%: files neither cached nor installed already, and every
// override as declared. It returns the overrides' declared total, which
// caps what applying them writes, and what is left for more.
func (s *Syncer) checkSpace(st *state, files []mrpack.File, overrides []override) (overrideBytes, spare int64, err error) {
	installed := map[string]string{}
	for _, rec := range st.Files {
		installed[rec.Path] = rec.SHA512
	}
	var need int64
	for _, f := range files {
		if installed[f.Path] == f.SHA512 || exists(s.Dir.Root(), s.cachePath(sha512Sum(f.SHA512))) {
			continue
		}
		need += f.Size
	}
	for _, o := range overrides {
		overrideBytes += int64(min(o.f.UncompressedSize64, mrpack.MaxFileBytes+1))
	}
	need += overrideBytes
	free := s.freeBytes()
	if need > free-free/20 {
		return 0, 0, modpackError(agentv1.ReasonModpackInvalid, "", "the pack needs %d bytes, the volume has %d free (less 5%%)", need, free)
	}
	return overrideBytes, free - free/20 - need, nil
}

// pending is one file of the index to install. replace is set when the
// destination is the runtime's own and must be unchanged at install.
type pending struct {
	f       mrpack.File
	sum     fetch.Checksum
	replace func() bool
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
	buf := make([]byte, 32<<10)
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

// installFiles also adds the mods to p that its own require (requiredMods).
func (s *Syncer) installFiles(ctx context.Context, st *state, p *Plan, staged []stagedOverride) error {
	need, err := s.requiredFiles(st, p.files)
	if err != nil {
		return err
	}
	if err := s.stage(ctx, p, need); err != nil {
		return err
	}
	added := s.requiredMods(ctx, st, p, s.modsOf(st, p, staged))
	if err := ctx.Err(); err != nil {
		return err
	}
	more, err := s.requiredFiles(st, added)
	if err != nil {
		return err
	}
	need, p.files = append(need, more...), append(p.files, added...)

	// Only now can we invalidate a successful install. A failed download
	// leaves the previous pack usable, including on an offline restart.
	st.Pack = ""
	if err := s.checkpoint(st); err != nil {
		return err
	}
	if err := s.installStaged(ctx, st, need); err != nil {
		return err
	}
	st.markAdded(added)
	return nil
}

func (s *Syncer) stage(ctx context.Context, p *Plan, need []pending) error {
	return forDownloads(ctx, need, func(in pending) error {
		return s.stageFile(ctx, p, in.f.Path, in.f.Downloads, in.sum, in.f.Size)
	})
}

func (s *Syncer) installStaged(ctx context.Context, st *state, need []pending) error {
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
	*st = state{}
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
	buf := make([]byte, 32<<10)
	for _, rec := range slices.Clone(st.Overrides) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if keep[rec.Path] {
			continue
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
