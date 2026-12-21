// Package addons installs the plugins, datapacks and mods the
// configuration lists, verified by checksum. Only files the runtime installed, and
// unchanged since, are ever replaced or removed.
package addons

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/internal/zipguard"
)

// cacheDir is the addon cache, relative to the data directory.
const cacheDir = "cache/qumine/addons"

const stateFile = "addons.json"

// maxAddonBytes caps a single download.
const maxAddonBytes = 1 << 30

// Error is an addon that could not be installed. Reason is an agent/v1
// termination reason.
type Error struct {
	Reason string
	Addon  string
	Err    error
}

func (e *Error) Error() string { return fmt.Sprintf("addon %s: %v", e.Addon, e.Err) }
func (e *Error) Unwrap() error { return e.Err }

// installed is a file the runtime installed.
type installed struct {
	Kind     runtimev1.AddonKind `json:"kind"`
	Name     string              `json:"name"`
	Path     string              `json:"path"`
	Checksum string              `json:"checksum"`
}

type state struct {
	Installed []installed `json:"installed"`
}

// Syncer installs addons into a data volume.
type Syncer struct {
	Dir        *datadir.Dir
	Downloader fetch.Downloader
	Log        *slog.Logger
	// Software is the server's software type; mods are checked against
	// its loader.
	Software                   runtimev1.SoftwareType
	GameVersion, LoaderVersion string
	// Owned, when set, reports whether the modpack owns a path, relative
	// to the data directory: an addon there is an AddonConflict, and a
	// removed addon's file there stays, no longer the addons'.
	Owned func(path string) bool
}

// Owns returns whether one of list installs to a path, relative to the
// data directory.
func Owns(list []runtimev1.Addon) func(path string) bool {
	paths := map[string]bool{}
	for _, a := range list {
		if p, err := addonPath(a); err == nil {
			paths[p] = true
		}
	}
	return func(p string) bool { return paths[p] }
}

func (s *Syncer) owned(p string) bool { return s.Owned != nil && s.Owned(p) }

// addonPath returns where an addon is installed, relative to the data
// directory.
func addonPath(a runtimev1.Addon) (string, error) {
	if a.Name == "" || strings.ContainsAny(a.Name, `/\`) || a.Name == "." || a.Name == ".." || strings.HasPrefix(a.Name, ".") {
		return "", fmt.Errorf("invalid addon name %q", a.Name)
	}
	switch a.Kind {
	case runtimev1.AddonPlugin:
		return "plugins/" + a.Name + ".jar", nil
	case runtimev1.AddonDatapack:
		return datadir.LevelName + "/datapacks/" + a.Name + ".zip", nil
	case runtimev1.AddonMod:
		return "mods/" + a.Name + ".jar", nil
	}
	return "", fmt.Errorf("unknown addon kind %q", a.Kind)
}

func key(kind runtimev1.AddonKind, name string) string {
	return string(kind) + "/" + strings.ToLower(name)
}

func (s *Syncer) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

// Check verifies the exact files and loader compatibility using scratch
// storage only. Discard each download before checking the next one, so a
// large collection needs room for just one addon.
func Check(ctx context.Context, dl fetch.Downloader, target runtimev1.Software, list []runtimev1.Addon) error {
	return CheckWithData(ctx, dl, target, list, nil, nil)
}

// CheckWithData also checks destinations against an optional read-only snapshot.
// freed lists paths the modpack will remove before installation.
func CheckWithData(ctx context.Context, dl fetch.Downloader, target runtimev1.Software, list []runtimev1.Addon, snapshot *datadir.Dir, freed map[string]bool) error {
	return CheckWithDiagnostics(ctx, dl, target, list, snapshot, freed, nil)
}

// CheckWithDiagnostics collects Fabric metadata during the same addon check.
func CheckWithDiagnostics(ctx context.Context, dl fetch.Downloader, target runtimev1.Software, list []runtimev1.Addon, snapshot *datadir.Dir, freed map[string]bool, scan *FabricScan) error {
	if len(list) == 0 {
		return nil
	}
	var st state
	if snapshot != nil {
		if err := snapshot.LoadState(stateFile, &st); err != nil {
			return err
		}
	}
	recorded := st.byPath()
	dir, err := os.MkdirTemp("", "qumine-addon-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	d, err := datadir.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	syncer := Syncer{Dir: d, Downloader: dl, Software: target.Type, GameVersion: target.Version, LoaderVersion: target.LoaderVersion}
	for _, a := range list {
		sum, err := fetch.ParseChecksum(a.Checksum)
		if err != nil {
			return &Error{Reason: agentv1.ReasonAddonChecksumMismatch, Addon: a.Name, Err: err}
		}
		p, err := addonPath(a)
		if err != nil {
			return &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: a.Name, Err: err}
		}
		if snapshot != nil && !freed[p] {
			check := Syncer{Dir: snapshot}
			if err := check.checkDestination(want{addon: a, path: p, sum: sum}, recorded); err != nil {
				return err
			}
		}
		if err := syncer.fetch(ctx, a, sum); err != nil {
			return err
		}
		file := syncer.cachePath(sum)
		if err := syncer.checkMod(want{addon: a, path: p, sum: sum}, file, scan); err != nil {
			return err
		}
		if err := d.Root().Remove(file); err != nil {
			return err
		}
	}
	return nil
}

func (st state) byPath() map[string]installed {
	recorded := map[string]installed{}
	for _, in := range st.Installed {
		recorded[in.Path] = in
	}
	return recorded
}

func (s *Syncer) checkDestination(w want, recorded map[string]installed) error {
	_, err := s.Dir.Root().Lstat(w.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &Error{Reason: agentv1.ReasonAddonConflict, Addon: w.addon.Name, Err: err}
	}
	_, err = s.checkExisting(w, recorded)
	return err
}

// checkExisting reports whether the requested bytes are already installed.
// A different file may only be replaced if it still matches our journal.
func (s *Syncer) checkExisting(w want, recorded map[string]installed) (bool, error) {
	if s.matches(w.path, w.sum) {
		return true, nil
	}
	in, owned := recorded[w.path]
	switch {
	case !owned:
		return false, &Error{Reason: agentv1.ReasonAddonConflict, Addon: w.addon.Name,
			Err: fmt.Errorf("%s exists and was not installed by the runtime; remove or rename it", w.path)}
	case !s.unchanged(in):
		return false, &Error{Reason: agentv1.ReasonAddonConflict, Addon: w.addon.Name,
			Err: fmt.Errorf("%s was changed since the runtime installed it; remove or rename it", w.path)}
	}
	return false, nil
}

// Sync makes the installed addons match the list.
func (s *Syncer) Sync(ctx context.Context, list []runtimev1.Addon) error {
	var st state
	if err := s.Dir.LoadState(stateFile, &st); err != nil {
		return err
	}
	wanted := map[string]want{}
	var order []string
	for _, a := range list {
		p, err := addonPath(a)
		if err != nil {
			return &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: a.Name, Err: err}
		}
		sum, err := fetch.ParseChecksum(a.Checksum)
		if err != nil {
			return &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: a.Name, Err: err}
		}
		if s.owned(p) {
			return &Error{Reason: agentv1.ReasonAddonConflict, Addon: a.Name,
				Err: fmt.Errorf("%s is installed by the modpack; remove the addon or exclude the path from the modpack", p)}
		}
		k := key(a.Kind, a.Name)
		wanted[k] = want{addon: a, path: p, sum: sum}
		order = append(order, k)
	}

	var obsolete []installed
	for _, in := range st.Installed {
		if w, ok := wanted[key(in.Kind, in.Name)]; !ok || w.path != in.Path {
			obsolete = append(obsolete, in)
		}
	}
	recorded := st.byPath()

	var need []want
	var inPlace []want
	for _, k := range order {
		w := wanted[k]
		if s.exists(w.path) {
			match, err := s.checkExisting(w, recorded)
			if err != nil {
				return err
			}
			if match {
				inPlace = append(inPlace, w)
				continue
			}
		}
		need = append(need, w)
	}

	errs := make([]error, len(need))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
admit:
	for i, w := range need {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			errs[i] = ctx.Err()
			break admit
		}
		wg.Go(func() {
			defer func() { <-sem }()
			errs[i] = s.fetch(ctx, w.addon, w.sum)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	// Check loader compatibility and any conflicts that appeared during
	// downloads before installing anything. Each write is still guarded.
	for _, w := range inPlace {
		if len(need) > 0 {
			if err := s.checkInstalled(w); err != nil {
				return err
			}
		}
		if err := s.checkMod(w, w.path, nil); err != nil {
			return err
		}
	}
	for _, w := range need {
		if s.exists(w.path) {
			if _, err := s.checkExisting(w, recorded); err != nil {
				return err
			}
		}
		if err := s.checkMod(w, s.cachePath(w.sum), nil); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	for _, w := range need {
		in, owned := recorded[w.path]
		if err := s.install(w, in, owned); err != nil {
			return err
		}
		s.log().Info("installed addon", "addon", w.addon.Name, "kind", w.addon.Kind, "path", w.path)
		// Recorded at once, so a later failure leaves it the runtime's own.
		in = installed{Kind: w.addon.Kind, Name: w.addon.Name, Path: w.path, Checksum: w.sum.String()}
		if i := slices.IndexFunc(st.Installed, func(x installed) bool { return x.Path == w.path }); i >= 0 {
			st.Installed[i] = in
		} else {
			st.Installed = append(st.Installed, in)
		}
		if err := s.Dir.SaveState(stateFile, st); err != nil {
			return err
		}
	}

	// Identical user files are adopted: from now on the runtime updates or
	// removes them like its own. Files can change while addons download,
	// so each is checked again under the lock file-manager writes take.
	err := s.Dir.Update(func() error {
		next := make([]installed, 0, len(order))
		for _, k := range order {
			w := wanted[k]
			if err := s.checkInstalled(w); err != nil {
				return err
			}
			next = append(next, installed{Kind: w.addon.Kind, Name: w.addon.Name, Path: w.path, Checksum: w.sum.String()})
		}
		// Keep obsolete entries in every progress save until all replacements
		// are in place. A failed removal will be retried on the next sync.
		for _, in := range obsolete {
			if s.owned(in.Path) {
				s.log().Info("leaving a removed addon's file to the modpack", "addon", in.Name, "path", in.Path)
				continue
			}
			replacement := wanted[key(in.Kind, in.Name)]
			if err := s.removeIfUnchanged(in, replacement.path); err != nil {
				return &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: in.Name, Err: fmt.Errorf("removing %s: %w", in.Path, err)}
			}
		}
		if slices.Equal(st.Installed, next) {
			return nil
		}
		return s.Dir.SaveState(stateFile, state{Installed: next})
	})
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, w := range wanted {
		keep[w.sum.FileName()] = true
	}
	s.pruneCache(keep)
	return nil
}

func (s *Syncer) checkInstalled(w want) error {
	if !s.matches(w.path, w.sum) {
		return &Error{Reason: agentv1.ReasonAddonConflict, Addon: w.addon.Name,
			Err: fmt.Errorf("%s changed while addons were installed; remove or rename it", w.path)}
	}
	return nil
}

type want struct {
	addon runtimev1.Addon
	path  string
	sum   fetch.Checksum
}

func (s *Syncer) cachePath(sum fetch.Checksum) string {
	return filepath.Join(cacheDir, sum.FileName())
}

func (s *Syncer) fetch(ctx context.Context, a runtimev1.Addon, sum fetch.Checksum) error {
	cached := s.cachePath(sum)
	if s.exists(cached) {
		if s.matches(cached, sum) {
			return nil
		}
		_ = s.Dir.Update(func() error { return s.Dir.Root().Remove(cached) })
	}
	var path string
	err := fetch.Retry(ctx, 3, func() error {
		f, name, err := s.Dir.CreateTemp(cacheDir, ".download-")
		if err != nil {
			return err
		}
		if _, err := s.Downloader.FetchTo(ctx, a.URL, f, sum, maxAddonBytes); err != nil {
			_ = s.Dir.Root().Remove(name)
			return err
		}
		path = name
		return nil
	})
	if err != nil {
		if _, ok := errors.AsType[*fetch.MismatchError](err); ok {
			return &Error{Reason: agentv1.ReasonAddonChecksumMismatch, Addon: a.Name, Err: err}
		}
		return &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: a.Name, Err: err}
	}
	// The file API writes the cache too, so publishing into it takes the
	// volume's lock; the download does not, so those writes never wait on it.
	if err := s.Dir.Update(func() error { return s.Dir.Root().Rename(path, cached) }); err != nil {
		_ = s.Dir.Root().Remove(path)
		return &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: a.Name, Err: err}
	}
	s.log().Info("downloaded addon", "addon", a.Name, "url", fetch.Redact(a.URL))
	return nil
}

// install copies w's cached file into place. Files can change while addons
// download, so the destination is checked again right before: an absent
// one is created without replacing what appeared meanwhile, a recorded
// one is replaced only while unchanged.
func (s *Syncer) install(w want, in installed, owned bool) error {
	root := s.Dir.Root()
	failed := func(err error) error {
		return &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: w.addon.Name, Err: fmt.Errorf("installing %s: %w", w.path, err)}
	}
	tmp, err := s.copyToTemp(s.cachePath(w.sum), w.path)
	if err != nil {
		return failed(err)
	}
	defer func() { _ = root.Remove(tmp) }()
	return s.Dir.Update(func() error {
		if owned && s.exists(w.path) {
			if !s.unchanged(in) {
				return &Error{Reason: agentv1.ReasonAddonConflict, Addon: w.addon.Name,
					Err: fmt.Errorf("%s was changed since the runtime installed it; remove or rename it", w.path)}
			}
			if err := root.Rename(tmp, w.path); err != nil {
				return failed(err)
			}
			return nil
		}
		err := root.Link(tmp, w.path)
		if err != nil && !errors.Is(err, fs.ErrExist) && !s.exists(w.path) {
			// A volume without hard links: the lock still keeps
			// file-manager writes out.
			err = root.Rename(tmp, w.path)
		}
		switch {
		case err == nil, s.matches(w.path, w.sum):
			return nil
		case s.exists(w.path):
			return &Error{Reason: agentv1.ReasonAddonConflict, Addon: w.addon.Name,
				Err: fmt.Errorf("%s appeared while the addon downloaded and was not installed by the runtime; remove or rename it", w.path)}
		}
		return failed(err)
	})
}

// Files in a mod jar that name the loaders it was built for.
const (
	fabricModJSON    = "fabric.mod.json"
	quiltModJSON     = "quilt.mod.json"
	neoForgeModsTOML = "META-INF/neoforge.mods.toml"
	forgeModsTOML    = "META-INF/mods.toml"
	jarManifest      = "META-INF/MANIFEST.MF"
)

// checkMod refuses a mod, at name relative to the data directory, that the
// server's loader cannot load: a file that is not a jar, or a jar built
// only for the other loader. Jars for several loaders and library jars
// pass; the loader itself checks game versions and dependencies.
func (s *Syncer) checkMod(w want, name string, scan *FabricScan) error {
	if w.addon.Kind != runtimev1.AddonMod {
		return nil
	}
	refuse := func(format string, args ...any) error {
		return &Error{Reason: agentv1.ReasonAddonIncompatible, Addon: w.addon.Name, Err: fmt.Errorf(format, args...)}
	}
	jar, size, err := datadir.OpenRegular(s.Dir.Root(), name)
	if err != nil {
		return refuse("reading mod: %v", err)
	}
	defer jar.Close()
	if err := zipguard.CheckJar(jar, size); err != nil {
		return refuse("%v", err)
	}
	zr, err := zip.NewReader(jar, size)
	if errors.Is(err, zip.ErrInsecurePath) {
		err = nil // only names; nothing is extracted
	}
	if err != nil {
		return refuse("%s is not a jar (%v); mods are jar files for %s", fetch.Redact(w.addon.URL), err, s.Software)
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		switch f.Name {
		case fabricModJSON, quiltModJSON, neoForgeModsTOML, forgeModsTOML, jarManifest:
			files[f.Name] = f
		}
	}
	has := func(n string) bool { return files[n] != nil }
	neoForge := has(neoForgeModsTOML) || has(forgeModsTOML)
	switch s.Software {
	case runtimev1.SoftwareQuilt:
		if neoForge && !has(fabricModJSON) && !has(quiltModJSON) {
			return refuse("this mod requires Forge or NeoForge, but the server runs Quilt")
		}
	case runtimev1.SoftwareFabric:
		if scan != nil && (files[fabricModJSON] == nil || !scan.record(w.path, files[fabricModJSON])) {
			scan.Unchecked = append(scan.Unchecked, w.path)
		}
		if err := s.checkFabric(files[fabricModJSON]); err != nil {
			return refuse("%v", err)
		}
		if has(quiltModJSON) && !has(fabricModJSON) && !neoForge {
			return refuse("this mod requires Quilt, but the server runs Fabric")
		}
		if neoForge && !has(fabricModJSON) && !has(quiltModJSON) {
			found := neoForgeModsTOML
			if !has(found) {
				found = forgeModsTOML
			}
			return refuse("this is a NeoForge or Forge mod (it has %s and no %s), but the server runs Fabric; use the mod's Fabric version",
				found, fabricModJSON)
		}
	case runtimev1.SoftwareForge:
		if has(neoForgeModsTOML) && !has(forgeModsTOML) {
			return refuse("this mod requires NeoForge, but the server runs Forge")
		}
		if (has(fabricModJSON) || has(quiltModJSON)) && !neoForge && !fmlModType(files[jarManifest]) {
			return refuse("this mod requires Fabric, but the server runs Forge")
		}
	case runtimev1.SoftwareNeoForge:
		if (has(fabricModJSON) || has(quiltModJSON)) && !neoForge && !fmlModType(files[jarManifest]) {
			return refuse("this is a Fabric mod (it has %s and no %s), but the server runs NeoForge; use the mod's NeoForge version",
				fabricModJSON, neoForgeModsTOML)
		}
	}
	return nil
}

// fmlModType reports whether a jar manifest declares FMLModType, which
// marks a NeoForge library.
func fmlModType(f *zip.File) bool {
	if f == nil {
		return false
	}
	r, err := f.Open()
	if err != nil {
		return false
	}
	defer r.Close()
	data, _ := io.ReadAll(io.LimitReader(r, 64<<10))
	for line := range strings.Lines(string(data)) {
		if name, _, ok := strings.Cut(line, ":"); ok && strings.EqualFold(name, "FMLModType") {
			return true
		}
	}
	return false
}

func (s *Syncer) exists(name string) bool {
	_, err := s.Dir.Root().Lstat(name)
	return err == nil
}

func (s *Syncer) verify(name string, sum fetch.Checksum) (bool, error) {
	f, _, err := datadir.OpenRegular(s.Dir.Root(), name)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sum.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return sum.Matches(h.Sum(nil)), nil
}

func (s *Syncer) matches(name string, sum fetch.Checksum) bool {
	ok, err := s.verify(name, sum)
	return err == nil && ok
}

func (s *Syncer) unchanged(in installed) bool {
	sum, err := fetch.ParseChecksum(in.Checksum)
	return err == nil && s.matches(in.Path, sum)
}

// The caller holds the volume lock.
func (s *Syncer) removeIfUnchanged(in installed, replacement string) error {
	old, err := s.Dir.Root().Lstat(in.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	// A case-only rename can still point to the file we just verified.
	if replacement != "" {
		current, err := s.Dir.Root().Lstat(replacement)
		if err != nil {
			return err
		}
		if os.SameFile(old, current) {
			return nil
		}
	}
	// A file that cannot be read now was not changed by hand.
	same := false
	if sum, err := fetch.ParseChecksum(in.Checksum); err == nil {
		same, err = s.verify(in.Path, sum)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		}
	}
	if !same {
		s.log().Info("keeping removed addon's file, it was changed by hand", "addon", in.Name, "path", in.Path)
		return nil
	}
	if err := s.Dir.Root().Remove(in.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s.log().Info("uninstalled addon", "addon", in.Name, "path", in.Path)
	return nil
}

// pruneCache removes cached files no listed addon uses, and stale
// temporary downloads.
func (s *Syncer) pruneCache(keep map[string]bool) {
	_ = s.Dir.Update(func() error {
		entries, err := fs.ReadDir(s.Dir.Root().FS(), cacheDir)
		if err != nil {
			return nil
		}
		for _, e := range entries {
			if !keep[e.Name()] {
				_ = s.Dir.Root().RemoveAll(filepath.Join(cacheDir, e.Name()))
			}
		}
		return nil
	})
}

// copyToTemp copies src to a new temporary file next to dst, both relative
// to the data directory, and returns its name.
func (s *Syncer) copyToTemp(src, dst string) (string, error) {
	in, _, err := datadir.OpenRegular(s.Dir.Root(), src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, name, err := s.Dir.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(0o644)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = s.Dir.Root().Remove(name)
		return "", err
	}
	return name, nil
}

// InstalledPaths returns the paths, relative to the data directory, of the
// addon files the runtime installed in d, as its state records them. It
// only reads; without a state file there are none.
func InstalledPaths(d *datadir.Dir) ([]string, error) {
	var st state
	if err := d.LoadState(stateFile, &st); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(st.Installed))
	for _, in := range st.Installed {
		out = append(out, in.Path)
	}
	return out, nil
}
