package modpack

import (
	"archive/zip"
	"context"
	"encoding/hex"
	"log/slog"
	"os"
	"path"
	"slices"
	"sync"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/modpack/mrpack"
)

// Plan owns a verified, open pack until Close. Checking it never changes
// the live installation, the software marker, or the managed file list.
type Plan struct {
	Name          string `json:"name,omitempty"`
	VersionID     string `json:"versionId,omitempty"`
	LoaderVersion string `json:"loaderVersion,omitempty"`
	ServerFiles   int    `json:"serverFiles"`
	Overrides     int    `json:"overrides"`
	DownloadBytes int64  `json:"downloadBytes"`
	sw            Software
	sum           fetch.Checksum
	exclude       []string
	files         []mrpack.File
	// left are the mods the index marks as not for servers.
	left      []mrpack.File
	overrides []override
	// spare is how many bytes the volume has for more than the pack declares,
	// guarded by larger while files download.
	spare  int64
	larger sync.Mutex
	// complete asks for the mods that a cached installation's own require.
	complete bool
	archive  *os.File
	embedded map[string]*zip.File // mod JARs supplied by a server ZIP
	identity string
	cached   bool // already installed; files and overrides may be empty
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
		p.identity = "serverzip:v2:" + sw.LoaderVersion + ":" + sum.String()
	}
	if s.Dir != nil && !datadir.Exists(path.Join(s.Dir.Path, datadir.Restoring)) {
		var st state
		if err := s.Dir.LoadState(stateFile, &st); err != nil {
			return nil, err
		}
		if err := p.matchInstalled(&st, owned); err != nil {
			return nil, err
		}
		// A cached server ZIP is only reopened for missing JARs. It is
		// still a cached install, so deleted overrides must stay deleted.
		if p.cached && (!serverZip || !s.needsArchive(st.Files)) {
			if !serverZip && !st.Completed {
				s.readLeft(ctx, p, spec, owned)
			}
			return p, ctx.Err()
		}
	}
	name, err := s.fetchArchive(ctx, spec, sum)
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

// readLeft reads an installed pack again, for the mods an earlier agent left
// out though others require them. The pack starts without, as it did.
func (s *Syncer) readLeft(ctx context.Context, p *Plan, spec *runtimev1.Modpack, owned func(string) bool) {
	err := func() error {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		name, _, err := s.Downloader.FetchFile(ctx, spec.URL, os.TempDir(), p.sum, maxPackBytes)
		if err != nil {
			return err
		}
		defer os.Remove(name)
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		pack, err := mrpack.Open(f, fi.Size())
		if err != nil {
			return err
		}
		p.left, p.complete = leftMods(pack.Index(), p.exclude, owned), true
		return nil
	}()
	if err != nil {
		s.log().Warn("could not look for mods that the installed modpack's own require; trying again at the next start", "err", err)
	}
}

// leftMods are the mods of the index that servers don't get, unless one of
// theirs requires them (requiredMods).
func leftMods(ix *mrpack.Index, exclude []string, owned func(string) bool) []mrpack.File {
	var out []mrpack.File
	for _, f := range ix.Files {
		if f.Server == mrpack.EnvUnsupported && isMod(f.Path) && !mrpack.Excluded(f.Path, exclude) && (owned == nil || !owned(f.Path)) {
			out = append(out, f)
		}
	}
	return out
}

// matchInstalled marks p as cached when st records the same pack, loader and
// excludes as installed whole.
func (p *Plan) matchInstalled(st *state, owned func(string) bool) error {
	if st.Pack != p.identity || st.Software != p.sw.key() || st.LoaderVersion == "" {
		return nil
	}
	if err := p.requireLoader(st.LoaderVersion); err != nil {
		return err
	}
	if !slices.Equal(st.Exclude, p.exclude) {
		return nil
	}
	for _, name := range slices.Concat(paths(st.Files, func(r fileRec) string { return r.Path }), paths(st.Overrides, func(r overrideRec) string { return r.Path })) {
		if owned != nil && owned(name) {
			return modpackError(agentv1.ReasonAddonConflict, "", "%s is installed by the modpack; remove the addon or add an exclude", name)
		}
	}
	p.Name, p.VersionID, p.cached = st.Name, st.VersionID, true
	p.ServerFiles, p.Overrides = len(st.Files), len(st.Overrides)
	return nil
}

// fetchArchive returns a verified temporary copy of the pack, which the
// caller removes. It stays off the game volume: a bootstrap may still need
// to populate it, and the first launch must see it empty.
func (s *Syncer) fetchArchive(ctx context.Context, spec *runtimev1.Modpack, sum fetch.Checksum) (string, error) {
	limit := int64(maxPackBytes)
	if spec.Format == runtimev1.ModpackServerZip {
		if spec.File != "" {
			return importArchive(spec.File, sum)
		}
		limit = maxServerZipBytes
	}
	var name string
	err := fetch.Retry(ctx, 3, func() error {
		var err error
		name, _, err = s.Downloader.FetchFile(ctx, spec.URL, os.TempDir(), sum, limit)
		return err
	})
	return name, err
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
	p.left = leftMods(ix, exclude, owned)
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

func (p *Plan) checkLoader(ix *mrpack.Index) error {
	sw := p.sw
	loader, version, err := ix.Loader()
	if err != nil {
		return &Error{Reason: agentv1.ReasonModpackIncompatible, Err: err}
	}
	if loader != sw.Type {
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

func (p *Plan) saveDir() string { return path.Join(replacedDir, hex.EncodeToString(p.sum.Sum[:6])) }

// dirs returns the folders the plan installs to.
func (p *Plan) dirs() []string {
	dirs := slices.Concat(
		paths(p.files, func(f mrpack.File) string { return path.Dir(f.Path) }),
		paths(p.overrides, func(o override) string { return path.Dir(o.rel) }))
	slices.Sort(dirs)
	return slices.Compact(dirs)
}
