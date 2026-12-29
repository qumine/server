package modpack

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/modpack/mrpack"
)

// Many packs mark a library as not for servers, as its page on Modrinth does,
// though one of their server mods requires it: the loader then refuses to
// start. The mods' own metadata tells. AddLibraries adds such a mod from the
// pack's index, with its checksum there.
//
// It decides once for a selection of pack, loader, excludes and mod addons,
// from the files that are there when all of these are. It is never why a
// server doesn't start. What it couldn't finish, it tries again only until the
// server was ready once: a server that runs is left alone.

const (
	librariesFile = "libraries.json"
	// librariesBudget bounds the search in all, downloads included. Operator
	// gives a start ten minutes by default.
	librariesBudget = 2 * time.Minute
)

// libraries is .qumine/libraries.json, apart from the pack's own record: the
// pack is whole without them.
type libraries struct {
	// For is the selection that was decided, or empty before that, and Done
	// whether for good.
	For  string `json:"for,omitempty"`
	Done bool   `json:"done,omitempty"`
	// Added are the files that are ours. It's written before they are placed,
	// and after they are removed.
	Added []library `json:"added,omitempty"`
}

type library struct {
	Path   string `json:"path"`
	SHA512 string `json:"sha512"`
}

// loadLibraries reads the journal. One that can't be read has no libraries:
// the files in it count as the owner's from then on.
func (s *Syncer) loadLibraries() libraries {
	var libs libraries
	if err := s.Dir.LoadState(librariesFile, &libs); err != nil {
		s.log().Warn("the record of added libraries can't be read", "err", err)
		return libraries{}
	}
	return libs
}

// selection names what the choice of libraries depends on.
func (st *state) selection(addons []runtimev1.Addon) string {
	var mods []string
	for _, a := range addons {
		if a.Kind == runtimev1.AddonMod {
			mods = append(mods, a.Name+" "+a.Checksum)
		}
	}
	slices.Sort(mods)
	b, _ := json.Marshal([]any{st.Pack, st.Software, st.LoaderVersion, st.Exclude, mods})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// AdoptLibraries takes over a pack whose libraries have no readable record, as
// an agent up to v0.9.2 leaves it, with the mod addons installed then. If there
// is a world, the server counts as one that ran with these mods. Whether it did
// so with this very pack, nothing tells for sure.
func (s *Syncer) AdoptLibraries(installed []runtimev1.Addon) {
	var st state
	root := s.Dir.Root()
	if exists(root, datadir.StateDir+"/"+librariesFile) && s.Dir.LoadState(librariesFile, new(libraries)) == nil ||
		s.Dir.LoadState(stateFile, &st) != nil || st.Pack == "" || strings.HasPrefix(st.Pack, "serverzip:") {
		return
	}
	if err := s.Dir.SaveState(librariesFile, libraries{For: st.selection(installed), Done: exists(root, "world/level.dat") || exists(root, "world/level.dat_old")}); err != nil {
		s.log().Warn("could not record the installed modpack's libraries", "err", err)
	}
}

// LibrariesWork records that the server was ready: from then on only another
// selection changes its libraries.
func LibrariesWork(d *datadir.Dir) error {
	var libs libraries
	if err := d.LoadState(librariesFile, &libs); err != nil || libs.Done || !exists(d.Root(), datadir.StateDir+"/"+librariesFile) {
		return err
	}
	libs.Done = true
	return d.SaveState(librariesFile, libs)
}

// AddLibraries installs the mods that the pack marks as not for servers but
// the server's mods require. It comes after the pack and the addons. Its only
// error is that of ctx.
func (s *Syncer) AddLibraries(ctx context.Context, p *Plan, addons []runtimev1.Addon) error {
	if p == nil || p.spec == nil {
		return nil
	}
	err := s.addLibraries(ctx, p, addons)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		s.log().Warn("could not find out whether the modpack's mods require others; trying again at the next start", "err", err)
	}
	return nil
}

func (s *Syncer) addLibraries(ctx context.Context, p *Plan, addons []runtimev1.Addon) error {
	var st state
	if err := s.Dir.LoadState(stateFile, &st); err != nil {
		return err
	}
	libs := s.loadLibraries()
	selection := st.selection(addons)
	switch {
	case libs.Done && libs.For == selection:
		return nil
	case libs.Done && libs.For == "":
		// It ran, though this couldn't be recorded before.
		libs.For = selection
		return s.Dir.SaveState(librariesFile, libs)
	}
	// Until this is decided, the next start decides.
	libs.For, libs.Done = selection, false
	if err := s.Dir.SaveState(librariesFile, libs); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(s.LibrariesBudget, librariesBudget))
	defer cancel()
	needed, unavailable, err := s.findLibraries(ctx, &st, p, &libs)
	if err != nil {
		return err
	}
	// Everything is downloaded and checked. What follows takes moments, and
	// no deadline cuts it short.
	if err := s.commitLibraries(&libs, needed, unavailable == nil); err != nil {
		return err
	}
	if unavailable == nil {
		s.pruneCache(cacheNames(&st))
	}
	return unavailable
}

// findLibraries returns what the server's mods require of those that the pack
// marks as not for servers: installed already, or in the cache. unavailable is
// why something may be missing among them. It changes no installed file.
func (s *Syncer) findLibraries(ctx context.Context, st *state, p *Plan, libs *libraries) (needed []candidate, unavailable, err error) {
	left := p.left
	if !p.indexed {
		if left, err = s.readLeft(ctx, p); err != nil {
			return nil, nil, err
		}
	}
	// A file that someone changed is theirs.
	libs.Added = slices.DeleteFunc(libs.Added, func(l library) bool { return exists(s.Dir.Root(), l.Path) && !s.isLibrary(l) })
	scan := newModScan(ctx, p.sw, s.dependencyOverrides(p.sw.Type))
	for _, name := range s.installedMods() {
		if !slices.ContainsFunc(libs.Added, func(l library) bool { return l.Path == name }) {
			scan.use(s.modAt(name, scan))
		}
	}
	var candidates []candidate
	if len(scan.missing()) > 0 && len(left) > 0 {
		candidates, unavailable = s.stageCandidates(ctx, st, p, left, libs)
		for i := range candidates {
			candidates[i].meta = s.modAt(candidates[i].name, scan)
		}
		needed = scan.choose(candidates, func(c candidate, id string) {
			s.log().Info("a server mod requires a mod that the modpack marks as not for servers", "path", c.f.Path, "mod", id)
		})
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if scan.limit.reached {
		// Guessing would be worse than what the loader says.
		return nil, nil, errors.New("the mods nest too many others")
	}
	if missing := scan.missing(); len(missing) == 0 {
		unavailable = nil
	} else if unavailable != nil {
		unavailable = fmt.Errorf("%s: %w", strings.Join(missing, ", "), unavailable)
	}
	return needed, unavailable, nil
}

// commitLibraries places the needed libraries and, if they are all, removes
// the others. The journal names every file of ours at every moment, so that an
// interrupted commit is finished by the next start.
func (s *Syncer) commitLibraries(libs *libraries, needed []candidate, all bool) error {
	want := make([]library, len(needed))
	for i, c := range needed {
		want[i] = library{Path: c.f.Path, SHA512: c.f.SHA512}
	}
	var others []library
	for _, l := range libs.Added {
		if !slices.Contains(want, l) {
			others = append(others, l)
		}
	}
	libs.Added = slices.Concat(want, others)
	if err := s.Dir.SaveState(librariesFile, libs); err != nil {
		return err
	}
	for _, l := range want {
		if exists(s.Dir.Root(), l.Path) {
			continue
		}
		if _, err := s.install(l.Path, sha512Sum(l.SHA512), nil); err != nil {
			return err
		}
	}
	if !all {
		return nil
	}
	libs.Done = true
	return s.dropLibraries(libs, others)
}

// dropLibraries removes the files of libs in drop, if nobody changed them.
func (s *Syncer) dropLibraries(libs *libraries, drop []library) error {
	for _, l := range drop {
		if err := s.removeIfUnchanged(l.Path, func() bool { return s.isLibrary(l) }); err != nil {
			return err
		}
	}
	libs.Added = slices.DeleteFunc(libs.Added, func(l library) bool { return slices.Contains(drop, l) })
	return s.Dir.SaveState(librariesFile, libs)
}

// settleLibraries makes way for the pack's own files and the addons, before
// these are installed, and gives up what the pack has recorded as its own in
// st. Those that the pack still lists stay, until AddLibraries has decided. No
// pack, or a server ZIP, has none. fresh is whether the pack isn't installed
// yet as it is to be.
//
// Whatever changes here, AddLibraries has to decide anew, also for a selection
// that was decided before. That is recorded before a file goes.
func (s *Syncer) settleLibraries(st *state, p *Plan, fresh bool) {
	libs := s.loadLibraries()
	none := p == nil || p.spec == nil
	var kept, drop []library
	for _, l := range libs.Added {
		at := func(f mrpack.File) bool { return f.Path == l.Path }
		if st.owns(l.Path) {
			continue
		}
		kept = append(kept, l)
		switch {
		case none, p.owned != nil && p.owned(l.Path):
			drop = append(drop, l)
		case !p.indexed:
		case slices.ContainsFunc(p.files, at), slices.ContainsFunc(p.overrides, func(o override) bool { return o.rel == l.Path }):
			// Ours until the pack has recorded what replaces it.
		case !slices.ContainsFunc(p.left, func(f mrpack.File) bool { return at(f) && f.SHA512 == l.SHA512 }):
			drop = append(drop, l)
		}
	}
	if len(kept) == len(libs.Added) && len(drop) == 0 && !fresh && (!none || libs.For == "") {
		return
	}
	libs.Added, libs.Done = kept, false
	if fresh || none {
		libs.For = ""
	}
	err := s.Dir.SaveState(librariesFile, libs)
	if err == nil {
		err = s.dropLibraries(&libs, drop)
	}
	if err != nil {
		s.log().Warn("could not remove a library that the server no longer needs", "err", err)
	}
}

// owns reports whether name is a file of the pack's.
func (st *state) owns(name string) bool {
	return slices.ContainsFunc(st.Files, func(f fileRec) bool { return f.Path == name }) ||
		slices.ContainsFunc(st.Overrides, func(o overrideRec) bool { return o.Path == name })
}

func (s *Syncer) libraryAt(name string) (library, bool) {
	added := s.loadLibraries().Added
	i := slices.IndexFunc(added, func(l library) bool { return l.Path == name })
	if i < 0 {
		return library{}, false
	}
	return added[i], true
}

// isLibrary reports whether the file is there as we installed it.
func (s *Syncer) isLibrary(l library) bool {
	same, err := verify(s.Dir.Root(), l.Path, sha512Sum(l.SHA512))
	return same && err == nil
}

// leftMods are the mods of the index that servers don't get.
func leftMods(ix *mrpack.Index, exclude []string) []mrpack.File {
	var out []mrpack.File
	for _, f := range ix.Files {
		if f.Server == mrpack.EnvUnsupported && isMod(f.Path) && !mrpack.Excluded(f.Path, exclude) {
			out = append(out, f)
		}
	}
	return out
}

// readLeft downloads the installed pack again to read its index.
func (s *Syncer) readLeft(ctx context.Context, p *Plan) ([]mrpack.File, error) {
	name, _, err := s.Downloader.FetchFile(ctx, p.spec.URL, os.TempDir(), p.sum, maxPackBytes)
	if err != nil {
		return nil, err
	}
	defer os.Remove(name)
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	pack, err := mrpack.Open(f, fi.Size())
	if err != nil {
		return nil, err
	}
	return leftMods(pack.Index(), p.exclude), nil
}

func isMod(p string) bool {
	return path.Dir(p) == "mods" && strings.EqualFold(path.Ext(p), ".jar")
}

// A candidate is a mod of the pack's that servers don't get, with its content
// at name in the data directory.
type candidate struct {
	f    mrpack.File
	name string
	meta modMeta
}

// stageCandidates gets what of left can be installed, and why some couldn't be
// had. A mod may only come from hosts that serve this pack's server files, or
// that packs on Modrinth may use: a platform that checks the server files of a
// pack has then checked every host it is downloaded from.
func (s *Syncer) stageCandidates(ctx context.Context, st *state, p *Plan, left []mrpack.File, libs *libraries) ([]candidate, error) {
	hosts := map[string]bool{}
	for _, h := range mrpack.Hosts {
		hosts[h] = true
	}
	host := func(u string) string {
		parsed, err := url.Parse(u)
		if err != nil {
			return ""
		}
		return strings.ToLower(parsed.Host)
	}
	hosts[host(p.spec.URL)] = true
	for _, f := range st.Files {
		for _, u := range f.URLs {
			hosts[host(u)] = true
		}
	}
	var out []candidate
	var need []pending
	var size int64
	for _, f := range left {
		if exists(s.Dir.Root(), f.Path) {
			// Another file there counts as the server's own.
			if slices.Contains(libs.Added, library{Path: f.Path, SHA512: f.SHA512}) {
				out = append(out, candidate{f: f, name: f.Path})
			}
			continue
		}
		f.Downloads = slices.DeleteFunc(slices.Clone(f.Downloads), func(u string) bool { return !hosts[host(u)] })
		in := pending{f: f, sum: sha512Sum(f.SHA512)}
		out, need = append(out, candidate{f: f, name: s.cachePath(in.sum)}), append(need, in)
		if !exists(s.Dir.Root(), s.cachePath(in.sum)) {
			size += f.Size
		}
	}
	free := s.freeBytes()
	if p.spare = free - free/20 - size; p.spare < 0 {
		return nil, fmt.Errorf("the mods to look through need %d bytes, the volume has %d free (less 5%%)", size, free)
	}
	var why error
	for _, err := range s.stage(ctx, p, need) {
		why = errors.Join(why, err)
	}
	return slices.DeleteFunc(out, func(c candidate) bool { return !exists(s.Dir.Root(), c.name) }), why
}

func (s *Syncer) installedMods() []string {
	entries, _ := fs.ReadDir(s.Dir.Root().FS(), "mods")
	var out []string
	for _, e := range entries {
		if name := path.Join("mods", e.Name()); isMod(name) && e.Type().IsRegular() {
			out = append(out, name)
		}
	}
	return out
}

func (s *Syncer) modAt(name string, scan *modScan) modMeta {
	if scan.limit.over() {
		return modMeta{}
	}
	f, size, err := datadir.OpenRegular(s.Dir.Root(), name)
	if err != nil {
		return modMeta{}
	}
	defer f.Close()
	return readMod(f, size, scan.sw, &scan.limit)
}

// dependencyOverrides reads the loader's own list of what mods don't require
// after all, or more: https://docs.fabricmc.net/players/troubleshooting/dependency-overrides
// and dependencyOverrides in NeoForge's config/fml.toml.
func (s *Syncer) dependencyOverrides(sw runtimev1.SoftwareType) dependencyOverrides {
	name := map[runtimev1.SoftwareType]string{
		runtimev1.SoftwareFabric: "config/fabric_loader_dependencies.json", runtimev1.SoftwareQuilt: "config/fabric_loader_dependencies.json",
		runtimev1.SoftwareNeoForge: "config/fml.toml",
	}[sw]
	if name == "" {
		return nil
	}
	b, err := datadir.ReadRegular(s.Dir.Root(), name, maxModMetaBytes)
	if err != nil {
		return nil
	}
	return readOverrides(b, sw)
}

// cacheNames are the cached files that st's need.
func cacheNames(st *state) map[string]bool {
	keep := map[string]bool{}
	for _, f := range st.Files {
		keep[sha512Sum(f.SHA512).FileName()] = true
	}
	return keep
}

// InstalledMods is what the mods folder says to the server's loader. All of it
// are IDs from the mods' own metadata.
type InstalledMods struct {
	// IDs are what the mods go by, and those nested in them.
	IDs map[string]bool
	// Missing has the mods that others require though they aren't there, each
	// with one that requires it.
	Missing map[string]string
	// LWJGL are the mods that bring a part of the library that games draw with.
	LWJGL []string
}

// ReadInstalledMods reads the mods folder. A mod that can't be read is left out.
func ReadInstalledMods(ctx context.Context, d *datadir.Dir, sw Software) InstalledMods {
	s := Syncer{Dir: d}
	scan := newModScan(ctx, sw, s.dependencyOverrides(sw.Type))
	out := InstalledMods{IDs: map[string]bool{}, Missing: map[string]string{}}
	for _, name := range s.installedMods() {
		m := s.modAt(name, scan)
		scan.use(m)
		if m.lwjgl && len(m.ids) > 0 {
			out.LWJGL = append(out.LWJGL, m.ids[len(m.ids)-1])
		}
	}
	for id := range scan.have {
		out.IDs[id] = !slices.Contains(loaderIDs, id)
	}
	for _, id := range scan.missing() {
		out.Missing[id] = scan.required[id]
	}
	return out
}
