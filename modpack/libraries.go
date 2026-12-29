package modpack

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
// start. The mods' own metadata tells. A mod is only ever added from the
// pack's index, with its checksum there.

// requiredBudget bounds the search for required mods in all, downloads
// included. Operator gives a start ten minutes by default.
const requiredBudget = 2 * time.Minute

// required is what state knows of the mods that the pack's own require.
type required struct {
	// Left are the mods that the index marks as not for servers, unless
	// Unread: then an earlier agent installed the pack.
	Left   []leftMod `json:"left,omitempty"`
	Unread bool      `json:"unread,omitempty"`
	// Mods stands for the content of the mods folder when the search ended, or
	// the server had run with it. While it's empty, or the folder has changed,
	// AddRequired looks again.
	Mods string `json:"mods,omitempty"`
}

type leftMod struct {
	Path   string   `json:"path"`
	SHA512 string   `json:"sha512"`
	Size   int64    `json:"size"`
	URLs   []string `json:"urls"`
}

// leftMods are the mods of the index that servers don't get, unless one of
// theirs requires them.
func leftMods(ix *mrpack.Index, exclude []string, owned func(string) bool) []leftMod {
	var out []leftMod
	for _, f := range ix.Files {
		if f.Server == mrpack.EnvUnsupported && isMod(f.Path) && !mrpack.Excluded(f.Path, exclude) && (owned == nil || !owned(f.Path)) {
			out = append(out, leftMod{Path: f.Path, SHA512: f.SHA512, Size: f.Size, URLs: f.Downloads})
		}
	}
	return out
}

func isMod(p string) bool {
	return path.Dir(p) == "mods" && strings.EqualFold(path.Ext(p), ".jar")
}

// AddRequired installs the mods that the pack p marks as not for servers but
// the server's mods require, from the files that are there once the pack and
// the addons are. It is never why a server doesn't start: what it can't do in
// time, it leaves as it was and tries again at the next start.
func (s *Syncer) AddRequired(ctx context.Context, p *Plan) error {
	if p == nil || p.spec == nil {
		return nil
	}
	st := new(state)
	if err := s.Dir.LoadState(stateFile, st); err != nil {
		return err
	}
	mods := s.modsDigest()
	switch {
	case st.Pack != p.identity || st.Required != nil && st.Required.Mods == mods:
		return nil
	case st.Required == nil:
		st.Required = &required{Unread: true}
		if p.ran {
			// The loader took these mods as they are.
			st.Required.Mods = mods
			return s.Dir.SaveState(stateFile, st)
		}
	}
	budget, cancel := context.WithTimeout(ctx, cmp.Or(s.RequiredBudget, requiredBudget))
	defer cancel()
	err := s.addRequired(budget, st, p)
	if err == nil {
		err = budget.Err()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		s.log().Warn("could not find out whether the modpack's mods require others; trying again at the next start", "err", err)
	}
	return nil
}

func (s *Syncer) addRequired(ctx context.Context, st *state, p *Plan) error {
	if st.Required.Unread {
		ix, err := s.readIndex(ctx, p)
		if err != nil {
			return err
		}
		st.Required = &required{Left: leftMods(ix, p.exclude, p.owned)}
		if err := s.checkpoint(st); err != nil {
			return err
		}
	}
	scan := newModScan(p.sw, s.dependencyOverrides(p.sw.Type))
	for _, name := range s.installedMods() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !slices.ContainsFunc(st.Files, func(r fileRec) bool { return r.Added && r.Path == name }) {
			scan.use(s.modAt(name, scan))
		}
	}
	var added []pending
	var unavailable error
	if len(scan.missing()) > 0 && len(st.Required.Left) > 0 {
		var candidates []candidate
		candidates, unavailable = s.stageCandidates(ctx, st, p)
		for i := range candidates {
			if err := ctx.Err(); err != nil {
				return err
			}
			candidates[i].meta = s.modAt(candidates[i].name, scan)
		}
		added = scan.choose(candidates, func(c candidate, id string) {
			s.log().Info("a server mod requires a mod that the modpack marks as not for servers", "path", c.f.Path, "mod", id)
		})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if scan.limit.reached {
		// Guessing would be worse than what the loader says.
		s.log().Warn("the mods nest too many others to tell what they require")
		added, unavailable = nil, nil
	}
	pending := unavailable != nil && len(scan.missing()) > 0
	if err := s.setAdded(ctx, st, added, pending || scan.limit.reached); err != nil {
		return err
	}
	if pending {
		if err := s.checkpoint(st); err != nil {
			return err
		}
		return fmt.Errorf("%s: %w", strings.Join(scan.missing(), ", "), unavailable)
	}
	st.Required.Mods = s.modsDigest()
	if err := s.Dir.SaveState(stateFile, st); err != nil {
		return err
	}
	s.pruneCache(cacheNames(st))
	return nil
}

// readIndex downloads the pack again, which an earlier agent installed.
func (s *Syncer) readIndex(ctx context.Context, p *Plan) (*mrpack.Index, error) {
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
	return pack.Index(), nil
}

// A candidate is a mod of the pack's that servers don't get, with its content
// at name in the data directory.
type candidate struct {
	f    mrpack.File
	name string
	meta modMeta
}

// stageCandidates gets what of the pack's other mods can be installed, and why
// some couldn't be had.
func (s *Syncer) stageCandidates(ctx context.Context, st *state, p *Plan) ([]candidate, error) {
	var out []candidate
	var need []pending
	var why error
	var size int64
	hosts := s.packHosts(st, p)
	for _, l := range st.Required.Left {
		c := candidate{f: mrpack.File{Path: l.Path, SHA512: l.SHA512, Size: l.Size}, name: l.Path}
		i := slices.IndexFunc(st.Files, func(r fileRec) bool { return r.Path == l.Path && r.Added && r.SHA512 == l.SHA512 })
		if exists(s.Dir.Root(), l.Path) {
			// Another file there counts as the server's own.
			if i >= 0 && s.fileUnchanged(st.Files[i]) {
				c.f.Downloads = l.URLs
				out = append(out, c)
			}
			continue
		}
		for _, u := range l.URLs {
			if parsed, err := url.Parse(u); err == nil && hosts[strings.ToLower(parsed.Host)] {
				c.f.Downloads = append(c.f.Downloads, u)
			}
		}
		in := pending{f: c.f, sum: sha512Sum(l.SHA512)}
		c.name = s.cachePath(in.sum)
		out, need = append(out, c), append(need, in)
		if len(c.f.Downloads) == 0 {
			s.log().Warn("not downloading a mod from a host that the pack's server files don't use", "path", l.Path)
		}
		if !exists(s.Dir.Root(), c.name) {
			size += l.Size
		}
	}
	free := s.freeBytes()
	if p.spare = free - free/20 - size; p.spare < 0 {
		return nil, fmt.Errorf("the mods to look through need %d bytes, the volume has %d free (less 5%%)", size, free)
	}
	for _, err := range s.stage(ctx, p, need) {
		why = errors.Join(why, err)
	}
	return slices.DeleteFunc(out, func(c candidate) bool { return !exists(s.Dir.Root(), c.name) }), why
}

// packHosts are the hosts a mod may come from that servers aren't meant to
// get: Modrinth's for any pack, and those that serve this pack and its server
// files. A platform that checks these before it installs a pack has then
// checked every host the pack is downloaded from.
func (s *Syncer) packHosts(st *state, p *Plan) map[string]bool {
	hosts := map[string]bool{}
	for _, h := range mrpack.Hosts {
		hosts[h] = true
	}
	urls := []string{p.spec.URL}
	for _, f := range st.Files {
		if !f.Added {
			urls = append(urls, f.URLs...)
		}
	}
	for _, u := range urls {
		if parsed, err := url.Parse(u); err == nil {
			hosts[strings.ToLower(parsed.Host)] = true
		}
	}
	return hosts
}

// setAdded installs the mods added, and removes those added before that
// nothing requires any more, unless keep.
func (s *Syncer) setAdded(ctx context.Context, st *state, added []pending, keep bool) error {
	files := make([]mrpack.File, len(added))
	paths := map[string]bool{}
	for i, in := range added {
		files[i], paths[in.f.Path] = in.f, true
	}
	need, err := s.requiredFiles(st, files)
	if err != nil {
		return err
	}
	if err := s.installStaged(ctx, st, need); err != nil {
		return err
	}
	stays := map[string]bool{}
	for i, r := range st.Files {
		st.Files[i].Added = r.Added || paths[r.Path]
		if !st.Files[i].Added || paths[r.Path] || keep {
			stays[r.Path] = true
		}
	}
	for _, o := range st.Overrides {
		stays[o.Path] = true
	}
	return s.remove(ctx, st, stays)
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

// modsDigest stands for the mods folder's names and sizes. A restored backup
// has the same.
func (s *Syncer) modsDigest() string {
	h := sha256.New()
	for _, name := range s.installedMods() {
		if fi, err := s.Dir.Root().Lstat(name); err == nil {
			fmt.Fprintf(h, "%s\x00%d\n", name, fi.Size())
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// worldSavedSinceInstall reports whether a server has saved the world since
// the pack was recorded. Loaders check what mods require before that.
func (s *Syncer) worldSavedSinceInstall() bool {
	pack, err := s.Dir.Root().Lstat(datadir.StateDir + "/" + stateFile)
	if err != nil {
		return false
	}
	level, err := s.Dir.Root().Lstat("world/level.dat")
	return err == nil && level.ModTime().After(pack.ModTime())
}

func (s *Syncer) modAt(name string, scan *modScan) modMeta {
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
