package modpack

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/qumine/server/addons"
	agentv1 "github.com/qumine/server/api/agent/v1"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/modpack/mrpack"
)

// Changes describes the next sync, excluding the archive and runtime itself.
type Changes struct {
	Add           []string `json:"add,omitempty"`
	Replace       []string `json:"replace,omitempty"`
	SaveOriginal  []string `json:"saveOriginal,omitempty"`
	Remove        []string `json:"remove,omitempty"`
	Preserve      []string `json:"preserve,omitempty"`
	DownloadBytes int64    `json:"downloadBytes"`
	StagingBytes  int64    `json:"stagingBytes"`
}

// FreedPaths returns only addon destinations vacated before addon sync.
// Preserved edits still need the normal addon conflict checks.
func (c *Changes) FreedPaths(addonPath func(string) bool) map[string]bool {
	if c == nil {
		return nil
	}
	freed := map[string]bool{}
	for _, name := range c.Remove {
		if addonPath(name) {
			freed[name] = true
		}
	}
	return freed
}

// Preview checks sources and compares the candidate with a read-only snapshot.
// Without a volume, assume a fresh installation. p must come from a Check
// that opened the archive, as every Check without a volume does.
func (s *Syncer) Preview(ctx context.Context, p *Plan, scan *addons.FabricScan) (*Changes, error) {
	var st state
	if s.Dir != nil {
		if err := s.Dir.LoadState(stateFile, &st); err != nil {
			return nil, err
		}
		if err := s.checkDestinations(&st, p); err != nil {
			return nil, err
		}
	}
	if p == nil {
		if st.empty() {
			return nil, nil
		}
		p = &Plan{}
	}
	c := new(Changes)
	cached := s.Dir != nil && st.Pack != "" && st.Pack == p.identity &&
		st.Software == p.sw.key() && st.LoaderVersion == p.LoaderVersion &&
		slices.Equal(st.Exclude, p.exclude) && !datadir.Exists(path.Join(s.Dir.Path, datadir.Restoring))
	var need []pending
	if s.Dir == nil {
		for _, f := range p.files {
			need = append(need, pending{f: f, sum: sha512Sum(f.SHA512)})
		}
	} else {
		if !cached && p.identity != "" {
			if _, _, err := s.checkSpace(&st, p.files, p.overrides); err != nil {
				return nil, err
			}
		}
		var err error
		need, err = s.requiredFiles(&st, p.files)
		if err != nil {
			return nil, err
		}
	}
	if err := s.previewFiles(ctx, c, p, need, scan); err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, f := range p.files {
		wanted[f.Path] = true
	}
	indexed := map[string]fileRec{}
	for _, r := range st.Files {
		indexed[r.Path] = r
	}
	old := map[string]overrideRec{}
	for _, r := range st.Overrides {
		old[r.Path] = r
	}
	buf := make([]byte, 32<<10)
	for _, o := range p.overrides {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		wanted[o.rel] = true
		if !cached {
			c.StagingBytes += int64(min(o.f.UncompressedSize64, mrpack.MaxFileBytes+1))
		}
		file, err := s.previewOverride(ctx, c, o, old[o.rel], indexed[o.rel], cached, buf)
		if err != nil {
			return nil, err
		}
		s.scanJar(ctx, scan, o.rel, file, o.f)
	}
	// Which of these a pack needs shows only once its mods are downloaded.
	// One installed already most likely stays.
	for _, f := range p.left {
		if r := indexed[f.Path]; r.Added && r.SHA512 == f.SHA512 && exists(s.Dir.Root(), f.Path) {
			wanted[f.Path] = true
			s.scanJar(ctx, scan, f.Path, f.Path, nil)
		}
	}
	for _, r := range st.Files {
		if !wanted[r.Path] && exists(s.Dir.Root(), r.Path) {
			c.drop(r.Path, s.fileUnchanged(r))
		}
	}
	for _, r := range st.Overrides {
		if !wanted[r.Path] && exists(s.Dir.Root(), r.Path) {
			c.drop(r.Path, s.overrideUnchanged(r, buf))
		}
	}
	return c, ctx.Err()
}

// previewFiles records what installing the needed index files takes and checks
// that those neither cached nor bundled can be downloaded.
func (s *Syncer) previewFiles(ctx context.Context, c *Changes, p *Plan, need []pending, scan *addons.FabricScan) error {
	missing := map[string]bool{}
	cached := map[string]string{} // by content, empty for one still to be staged
	var remote []pending
	for _, in := range need {
		missing[in.f.Path] = true
		if in.replace != nil {
			c.Replace = append(c.Replace, in.f.Path)
		} else {
			c.Add = append(c.Add, in.f.Path)
		}
		if _, ok := cached[in.f.SHA512]; ok {
			continue
		}
		cached[in.f.SHA512] = ""
		if s.Dir != nil {
			cache := s.cachePath(in.sum)
			if ok, _ := verify(s.Dir.Root(), cache, in.sum); ok {
				cached[in.f.SHA512] = cache
				continue
			}
		}
		c.StagingBytes += in.f.Size
		if p.embedded == nil {
			c.DownloadBytes += in.f.Size
			remote = append(remote, in)
		}
	}
	if err := s.checkDownloads(ctx, remote); err != nil {
		return err
	}
	for _, f := range p.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		file := f.Path
		if missing[f.Path] {
			file = cached[f.SHA512]
		}
		s.scanJar(ctx, scan, f.Path, file, p.embedded[f.Path])
	}
	return nil
}

func (c *Changes) drop(name string, unchanged bool) {
	if unchanged {
		c.Remove = append(c.Remove, name)
	} else {
		c.Preserve = append(c.Preserve, name)
	}
}

func (s *Syncer) previewOverride(ctx context.Context, c *Changes, o override, rec overrideRec, index fileRec, cached bool, buf []byte) (string, error) {
	name := o.rel
	if s.Dir == nil {
		c.Add = append(c.Add, name)
		return "", nil
	}
	fi, err := s.Dir.Root().Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		if cached {
			c.Preserve = append(c.Preserve, name)
			return name, nil
		}
		c.Add = append(c.Add, name)
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", modpackError(agentv1.ReasonModpackConflict, name, "is not a regular file")
	}
	managed := rec.Path != ""
	if !cached {
		h := sha256.New()
		if err := readEntry(ctx, o.f, h, buf); err != nil {
			if ctx.Err() != nil {
				return "", err
			}
			return "", &Error{Reason: agentv1.ReasonModpackInvalid, Path: name, Err: err}
		}
		same, err := verifyWithBuffer(s.Dir.Root(), name, fetch.Checksum{Algorithm: "sha256", Sum: h.Sum(nil)}, buf)
		if err != nil || same {
			return name, err
		}
	}
	if managed && !s.overrideUnchanged(rec, buf) {
		c.Preserve = append(c.Preserve, name)
		return name, nil
	}
	if cached {
		return name, nil
	}
	if index.Path != "" && !s.fileUnchanged(index) {
		return "", changedByHand(name)
	}
	if !managed && index.Path == "" {
		c.SaveOriginal = append(c.SaveOriginal, name)
	}
	c.Replace = append(c.Replace, name)
	return "", nil
}

// Stream one embedded JAR at a time to scratch storage for random access.
func (s *Syncer) scanJar(ctx context.Context, scan *addons.FabricScan, name, file string, z *zip.File) {
	if scan == nil || path.Dir(name) != "mods" || !strings.EqualFold(path.Ext(name), ".jar") {
		return
	}
	if file != "" {
		scan.InspectFile(name, s.Dir.Root(), file)
		return
	}
	if z != nil && z.UncompressedSize64 <= mrpack.MaxFileBytes {
		f, err := os.CreateTemp("", "qumine-jar-*")
		if err == nil {
			defer os.Remove(f.Name())
			defer f.Close()
			if readEntry(ctx, z, f, make([]byte, 32<<10)) == nil {
				scan.Inspect(name, f, int64(z.UncompressedSize64))
				return
			}
		}
	}
	scan.Unchecked = append(scan.Unchecked, name)
}
