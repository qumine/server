package modpack

import (
	"context"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/modpack/mrpack"
)

// Many packs mark a library as not for servers, as its page on Modrinth does,
// though one of their server mods requires it: the loader then refuses to
// start. The mods' own metadata tells. A mod is only ever added from the
// pack's index, with its checksum there.

func isMod(p string) bool {
	return path.Dir(p) == "mods" && strings.EqualFold(path.Ext(p), ".jar")
}

// modsOf are the files, relative to the data directory, of the mods the server
// will have: the pack's, installed or in the cache, its staged overrides, and
// those that addons or people put there.
func (s *Syncer) modsOf(st *state, p *Plan, staged []stagedOverride) []string {
	var out []string
	known := map[string]bool{}
	for _, f := range p.files {
		if !isMod(f.Path) {
			continue
		}
		known[f.Path] = true
		name := s.cachePath(sha512Sum(f.SHA512))
		if !exists(s.Dir.Root(), name) {
			name = f.Path
		}
		out = append(out, name)
	}
	for _, o := range staged {
		if isMod(o.rel) {
			known[o.rel] = true
			out = append(out, o.tmp)
		}
	}
	// The pack's own files that this version of it dropped go.
	for _, f := range st.Files {
		known[f.Path] = true
	}
	for _, o := range st.Overrides {
		known[o.Path] = true
	}
	for _, name := range s.installedMods() {
		if !known[name] {
			out = append(out, name)
		}
	}
	return out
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

// requiredMods returns which mods of p.left the mods in the files require,
// directly or through each other, staged in the cache. It fails nothing: the
// loader says best what a server lacks.
func (s *Syncer) requiredMods(ctx context.Context, st *state, p *Plan, files []string) []mrpack.File {
	if len(p.left) == 0 {
		return nil
	}
	have, required := map[string]bool{"minecraft": true, "java": true}, map[string]bool{}
	for _, id := range loaderIDs {
		have[id] = true
	}
	use := func(m modMeta) {
		for _, id := range m.provides {
			have[id] = true
		}
		for _, id := range m.requires {
			required[id] = true
		}
	}
	read := func(name string) modMeta {
		f, size, err := datadir.OpenRegular(s.Dir.Root(), name)
		if err != nil {
			return modMeta{}
		}
		defer f.Close()
		return readMod(f, size, p.sw)
	}
	for _, name := range files {
		if ctx.Err() != nil {
			return nil
		}
		use(read(name))
	}
	missing := func(id string) bool { return required[id] && !have[id] }
	if !slices.ContainsFunc(slices.Collect(maps.Keys(required)), missing) {
		return nil
	}

	candidates := s.stageCandidates(ctx, st, p)
	metas := make([]modMeta, len(candidates))
	for i, f := range candidates {
		metas[i] = read(s.cachePath(sha512Sum(f.SHA512)))
	}
	var out []mrpack.File
	for {
		// All that offer a missing mod: the loader picks the version.
		var next []int
		for i, m := range metas {
			if j := slices.IndexFunc(m.ids, missing); j >= 0 {
				s.log().Info("adding a mod that the modpack marks as not for servers, as a server mod requires it", "path", candidates[i].Path, "mod", m.ids[j])
				next = append(next, i)
			}
		}
		if len(next) == 0 {
			return out
		}
		for _, i := range next {
			use(metas[i])
			out = append(out, candidates[i])
			metas[i] = modMeta{}
		}
	}
}

// stageCandidates downloads the mods of p.left that can be installed. Those
// that can't be had are left out.
func (s *Syncer) stageCandidates(ctx context.Context, st *state, p *Plan) []mrpack.File {
	var need []pending
	var size int64
	for _, f := range p.left {
		ours := slices.ContainsFunc(st.Files, func(r fileRec) bool { return r.Path == f.Path && s.fileUnchanged(r) }) ||
			slices.ContainsFunc(st.Overrides, func(r overrideRec) bool { return r.Path == f.Path && s.overrideUnchanged(r, nil) })
		if exists(s.Dir.Root(), f.Path) && !ours {
			continue // read as a mod of its own already
		}
		in := pending{f: f, sum: sha512Sum(f.SHA512)}
		need = append(need, in)
		if !exists(s.Dir.Root(), s.cachePath(in.sum)) {
			size += f.Size
		}
	}
	if size > p.spare {
		s.log().Warn("no space to look for mods that the modpack's own require", "bytes", size)
		return nil
	}
	p.spare -= size
	_ = forDownloads(ctx, need, func(in pending) error {
		err := s.stageFile(ctx, p, in.f.Path, in.f.Downloads, in.sum, in.f.Size)
		if err != nil {
			s.log().Warn("a mod that others may require can't be downloaded", "path", in.f.Path, "err", err)
		}
		return nil
	})
	var out []mrpack.File
	for _, in := range need {
		if exists(s.Dir.Root(), s.cachePath(in.sum)) {
			out = append(out, in.f)
		}
	}
	return out
}

// completeInstalled adds the mods that those of a pack an earlier agent
// installed require. It changes nothing else.
func (s *Syncer) completeInstalled(ctx context.Context, st *state, p *Plan) error {
	free := s.freeBytes()
	p.spare = free - free/20
	added := s.requiredMods(ctx, st, p, s.installedMods())
	if err := ctx.Err(); err != nil {
		return err
	}
	need, err := s.requiredFiles(st, added)
	if err != nil {
		return err
	}
	if err := s.installStaged(ctx, st, need); err != nil {
		return err
	}
	st.markAdded(added)
	st.Completed = true
	if err := s.Dir.SaveState(stateFile, st); err != nil {
		return err
	}
	s.pruneCache(cacheNames(st))
	return nil
}

func (st *state) markAdded(files []mrpack.File) {
	for i, rec := range st.Files {
		st.Files[i].Added = slices.ContainsFunc(files, func(f mrpack.File) bool { return f.Path == rec.Path }) || rec.Added
	}
}
