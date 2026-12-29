// Package modpack installs Modrinth packs and self-contained server ZIPs.
// It journals ownership in .qumine/modpack.json and only replaces or removes
// unchanged managed files. Overrides save an original before replacing it.
package modpack

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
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
)

type Software struct {
	Type    runtimev1.SoftwareType
	Version string
	// LoaderVersion is the exact release pin, including any build suffix.
	LoaderVersion string
	// ResolveLoader allows the upstream resolver to install exactly the
	// required loader. Prepared images and explicit pins remain strict. For a
	// server ZIP, which names no loader, it only adds or removes lwjgl3ify.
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
	Settings      *Settings     `json:"settings,omitempty"`
	Files         []fileRec     `json:"files,omitempty"`
	Overrides     []overrideRec `json:"overrides,omitempty"`
	Replaced      []replacedRec `json:"replaced,omitempty"`
	// Staging lists the folders an unfinished install puts temporary files in.
	Staging []string `json:"staging,omitempty"`
}

func (st *state) empty() bool { return st.Pack == "" && len(st.Files) == 0 && len(st.Overrides) == 0 }

type Syncer struct {
	Dir        *datadir.Dir
	Downloader fetch.Downloader
	Log        *slog.Logger
	// FreeBytes returns the volume's free bytes; nil asks the file system.
	FreeBytes func() int64
	// LibrariesBudget bounds the search of AddLibraries; 0 is 2 minutes.
	LibrariesBudget time.Duration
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

func paths[T any](xs []T, fn func(T) string) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = fn(x)
	}
	return out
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

// CountMods counts the mods that d has from the modpack: the JARs under mods/,
// from its index or its overrides, without those the owner deleted.
func CountMods(d *datadir.Dir) (int, error) {
	var st struct {
		Files     []pathRecord `json:"files"`
		Overrides []pathRecord `json:"overrides"`
	}
	if err := d.LoadState(stateFile, &st); err != nil {
		return 0, err
	}
	n := 0
	for _, f := range slices.Concat(st.Files, st.Overrides) {
		if strings.HasPrefix(f.Path, "mods/") && strings.EqualFold(path.Ext(f.Path), ".jar") && exists(d.Root(), f.Path) {
			n++
		}
	}
	return n, nil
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
