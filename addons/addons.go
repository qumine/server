// Package addons installs the plugins, datapacks and mods the
// configuration lists, verified by checksum. Only files the runtime installed, and
// unchanged since, are ever replaced or removed.
package addons

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
)

// cacheDir is the addon cache, relative to the data directory.
const cacheDir = "cache/qumine/addons"

const stateFile = "addons.json"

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

func conflict(addon, format string, args ...any) error {
	return &Error{Reason: agentv1.ReasonAddonConflict, Addon: addon, Err: fmt.Errorf(format, args...)}
}

type installed struct {
	Kind     runtimev1.AddonKind `json:"kind"`
	Name     string              `json:"name"`
	Path     string              `json:"path"`
	Checksum string              `json:"checksum"`
}

type state struct {
	Installed []installed `json:"installed"`
}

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
	if a.Name == "" || strings.ContainsAny(a.Name, `/\`) || strings.HasPrefix(a.Name, ".") {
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
	return CheckWithDiagnostics(ctx, dl, target, list, nil, nil, nil)
}

// CheckWithDiagnostics also checks destinations against an optional read-only
// snapshot, where freed lists the paths the modpack will remove before
// installation, and collects Fabric metadata into an optional scan.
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
		w := want{addon: a, path: p, sum: sum}
		if snapshot != nil && !freed[p] {
			check := Syncer{Dir: snapshot}
			if err := check.checkDestination(w, recorded); err != nil {
				return err
			}
		}
		if err := syncer.fetch(ctx, a, sum); err != nil {
			return err
		}
		file := syncer.cachePath(sum)
		if err := syncer.checkMod(w, file, scan); err != nil {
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
		return false, conflict(w.addon.Name, "%s exists and was not installed by the runtime; remove or rename it", w.path)
	case !s.unchanged(in):
		return false, conflict(w.addon.Name, "%s was changed since the runtime installed it; remove or rename it", w.path)
	}
	return false, nil
}

// Sync makes the installed addons match the list.
func (s *Syncer) Sync(ctx context.Context, list []runtimev1.Addon) error {
	var st state
	if err := s.Dir.LoadState(stateFile, &st); err != nil {
		return err
	}
	wanted, err := s.wanted(list)
	if err != nil {
		return err
	}
	recorded := st.byPath()
	var need, inPlace []want
	for _, w := range wanted {
		match := false
		if s.exists(w.path) {
			if match, err = s.checkExisting(w, recorded); err != nil {
				return err
			}
		}
		if match {
			inPlace = append(inPlace, w)
		} else {
			need = append(need, w)
		}
	}
	if err := fetch.Each(ctx, need, func(w want) error { return s.fetch(ctx, w.addon, w.sum) }); err != nil {
		return err
	}
	if err := s.preflight(need, inPlace, recorded); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The complete old journal decides what to remove: installing replaces
	// entries by path only.
	before := slices.Clone(st.Installed)
	for _, w := range need {
		in, owned := recorded[w.path]
		if err := s.install(w, in, owned); err != nil {
			return err
		}
		s.log().Info("installed addon", "addon", w.addon.Name, "kind", w.addon.Kind, "path", w.path)
		// Recorded at once, so a later failure leaves it the runtime's own.
		st.record(w.installed())
		if err := s.Dir.SaveState(stateFile, st); err != nil {
			return err
		}
	}
	if err := s.Dir.Update(func() error { return s.commit(st, before, wanted) }); err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, w := range wanted {
		keep[w.sum.FileName()] = true
	}
	s.pruneCache(keep)
	return nil
}

// wanted resolves the list to destinations and checksums.
func (s *Syncer) wanted(list []runtimev1.Addon) ([]want, error) {
	out := make([]want, 0, len(list))
	for _, a := range list {
		p, err := addonPath(a)
		if err != nil {
			return nil, &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: a.Name, Err: err}
		}
		sum, err := fetch.ParseChecksum(a.Checksum)
		if err != nil {
			return nil, &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: a.Name, Err: err}
		}
		if s.owned(p) {
			return nil, conflict(a.Name, "%s is installed by the modpack; remove the addon or exclude the path from the modpack", p)
		}
		out = append(out, want{addon: a, path: p, sum: sum})
	}
	return out, nil
}

// preflight checks loader compatibility and any conflicts that appeared
// during downloads before anything is installed. Each write is still guarded.
func (s *Syncer) preflight(need, inPlace []want, recorded map[string]installed) error {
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
	return nil
}

// commit removes addons no longer listed and records the final list. The
// caller holds the lock file-manager writes take: files can change while
// addons download, so each is checked again. Identical user files are
// adopted: from now on the runtime updates or removes them like its own.
func (s *Syncer) commit(st state, before []installed, wanted []want) error {
	next := make([]installed, 0, len(wanted))
	paths := map[string]string{}
	for _, w := range wanted {
		if err := s.checkInstalled(w); err != nil {
			return err
		}
		next = append(next, w.installed())
		paths[key(w.addon.Kind, w.addon.Name)] = w.path
	}
	// Obsolete entries stayed in every progress save until all replacements
	// were in place. A failed removal will be retried on the next sync.
	for _, in := range before {
		replacement := paths[key(in.Kind, in.Name)]
		if replacement == in.Path {
			continue
		}
		if s.owned(in.Path) {
			s.log().Info("leaving a removed addon's file to the modpack", "addon", in.Name, "path", in.Path)
			continue
		}
		if err := s.removeIfUnchanged(in, replacement); err != nil {
			return &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: in.Name, Err: fmt.Errorf("removing %s: %w", in.Path, err)}
		}
	}
	if slices.Equal(st.Installed, next) {
		return nil
	}
	return s.Dir.SaveState(stateFile, state{Installed: next})
}

func (st *state) record(in installed) {
	if i := slices.IndexFunc(st.Installed, func(x installed) bool { return x.Path == in.Path }); i >= 0 {
		st.Installed[i] = in
	} else {
		st.Installed = append(st.Installed, in)
	}
}

func (s *Syncer) checkInstalled(w want) error {
	if !s.matches(w.path, w.sum) {
		return conflict(w.addon.Name, "%s changed while addons were installed; remove or rename it", w.path)
	}
	return nil
}

type want struct {
	addon runtimev1.Addon
	path  string
	sum   fetch.Checksum
}

func (w want) installed() installed {
	return installed{Kind: w.addon.Kind, Name: w.addon.Name, Path: w.path, Checksum: w.sum.String()}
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
