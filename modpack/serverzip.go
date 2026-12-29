package modpack

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path"
	"strings"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/modpack/mrpack"
	"github.com/qumine/server/zipguard"
)

func openImport(name string) (*os.File, error) {
	root, err := os.OpenRoot(cmp.Or(os.Getenv(runtimev1.EnvPackImports), runtimev1.PackImports))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, _, err := datadir.OpenRegular(root, name)
	return f, err
}

// Snapshot local inputs so a changed mount cannot substitute content after verification.
func importArchive(name string, sum fetch.Checksum) (string, error) {
	src, err := openImport(name)
	if err != nil {
		return "", err
	}
	defer src.Close()
	dst, err := os.CreateTemp("", "qumine-pack-*")
	if err != nil {
		return "", err
	}
	h := sum.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, maxServerZipBytes+1))
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxServerZipBytes {
		err = fetch.ErrTooLarge
	}
	if err == nil && !sum.Matches(h.Sum(nil)) {
		err = &fetch.MismatchError{Want: sum.String(), Got: sum.Algorithm + ":" + hex.EncodeToString(h.Sum(nil))}
	}
	if err != nil {
		os.Remove(dst.Name())
		return "", err
	}
	return dst.Name(), nil
}

// Backups omit the download cache. Reopen the pinned archive only when
// neither the installed file nor its verified cached copy can serve a repair.
func (s *Syncer) needsArchive(files []fileRec) bool {
	for _, f := range files {
		if !exists(s.Dir.Root(), f.Path) {
			sum := sha512Sum(f.SHA512)
			if ok, _ := verify(s.Dir.Root(), s.cachePath(sum), sum); !ok {
				return true
			}
		}
	}
	return false
}

// skippedEntry reports directories and the metadata macOS adds to archives.
func skippedEntry(f *zip.File, name string) bool {
	return f.FileInfo().IsDir() || strings.HasPrefix(name, "__MACOSX/") || path.Base(name) == ".DS_Store"
}

// A publisher may wrap the entire server in one directory. Never strip a
// content directory or mistake a client's overrides tree for the server.
func serverRoot(files []*zip.File) (string, error) {
	var root string
	flat := false
	for _, f := range files {
		name := strings.TrimSuffix(f.Name, "/")
		if err := mrpack.CheckPath(name); err != nil {
			return "", err
		}
		if f.Mode().Type() != 0 && f.Mode().Type() != fs.ModeDir {
			return "", fmt.Errorf("unsafe ZIP entry %q", f.Name)
		}
		if skippedEntry(f, name) {
			continue
		}
		first, _, nested := strings.Cut(name, "/")
		if !nested || root != "" && first != root {
			flat = true
		}
		root = first
	}
	if flat || root == "" || serverDir(root) || mrpack.Reserved(root) {
		return "", nil
	}
	switch root {
	case "overrides", "client-overrides", "server-overrides":
		return "", nil
	}
	return root + "/", nil
}

// Only server content belongs on the game volume. Root launchers, JVM
// arguments, libraries, operator settings and supplied saves stay out.
func serverContent(name string) bool {
	dir, _, ok := strings.Cut(name, "/")
	if !ok {
		return false
	}
	return serverDir(dir) && !mrpack.Reserved(name)
}

func serverDir(dir string) bool {
	switch dir {
	case "mods", "config", "defaultconfigs", "kubejs", "scripts", "global_packs", "openloader", "patchouli_books", "resources", "crafttweaker", "world",
		"structures", "resourcepacks", "datapacks", "local":
		return true
	}
	return false
}

// Embedded yields the files that the plan of a server ZIP installs, by where
// Apply writes them, with the archive entry each comes from. A program that
// judges a pack before it is installed can use these instead of looking for
// them itself, as a folder or another archive may be around the server. The
// entries can be read until Close. A cached plan may have none.
func (p *Plan) Embedded() iter.Seq2[string, *zip.File] {
	return func(yield func(string, *zip.File) bool) {
		if p.embedded == nil {
			return
		}
		for _, f := range p.files {
			if e := p.embedded[f.Path]; e != nil && !yield(f.Path, e) {
				return
			}
		}
		for _, o := range p.overrides {
			if !yield(o.rel, o.f) {
				return
			}
		}
	}
}

// Only unwrap a single archive accompanied by documentation. ZIPs under
// datapacks/ and other content directories are game files, not wrappers.
func wrappedServer(files []*zip.File, root string) *zip.File {
	var inner *zip.File
	for _, f := range files {
		name := strings.TrimPrefix(f.Name, root)
		if skippedEntry(f, name) {
			continue
		}
		if strings.Contains(name, "/") {
			return nil
		}
		switch strings.ToLower(path.Ext(name)) {
		case ".txt", ".md":
		case ".zip":
			if inner != nil {
				return nil
			}
			inner = f
		default:
			return nil
		}
	}
	return inner
}

func (p *Plan) serverEntries(ctx context.Context, r io.ReaderAt, size int64) ([]*zip.File, string, error) {
	for depth := 0; ; depth++ {
		if err := zipguard.CheckJar(r, size); err != nil {
			return nil, "", err
		}
		z, err := zip.NewReader(r, size)
		if err != nil {
			return nil, "", err
		}
		root, err := serverRoot(z.File)
		if err != nil {
			return nil, "", err
		}
		inner := wrappedServer(z.File, root)
		if inner == nil {
			return z.File, root, nil
		}
		if depth != 0 {
			return nil, "", errors.New("only one server ZIP wrapper is supported")
		}
		if inner.UncompressedSize64 > maxServerZipBytes {
			return nil, "", fetch.ErrTooLarge
		}
		tmp, err := os.CreateTemp("", "qumine-inner-*")
		if err != nil {
			return nil, "", err
		}
		// As with the verified outer archive, the plan owns the open
		// descriptor. No archive-supplied path reaches the filesystem.
		if err := os.Remove(tmp.Name()); err != nil {
			tmp.Close()
			return nil, "", err
		}
		if err := readEntry(ctx, inner, tmp, make([]byte, 32<<10)); err != nil {
			tmp.Close()
			return nil, "", err
		}
		p.Close()
		p.archive = tmp
		r, size = tmp, int64(inner.UncompressedSize64)
	}
}

// ServerPackCreator emits its own manifest.json next to the bundled mods.
// Only check its pins. Never use its file list as paths or download inputs.
func (p *Plan) checkServerManifest(ctx context.Context, f *zip.File, buf []byte) error {
	var m struct{ ServerPackCreatorVersion, MinecraftVersion, Modloader, ModloaderVersion, ManifestType string }
	if f.UncompressedSize64 > mrpack.MaxIndexBytes {
		return modpackError(agentv1.ReasonModpackInvalid, f.Name, "manifest is too large")
	}
	var data bytes.Buffer
	if err := readEntry(ctx, f, &data, buf); err != nil {
		return &Error{Reason: agentv1.ReasonModpackInvalid, Path: f.Name, Err: err}
	}
	if json.Unmarshal(data.Bytes(), &m) != nil || m.ServerPackCreatorVersion == "" || m.ManifestType != "" {
		return modpackError(agentv1.ReasonModpackInvalid, f.Name, "expected a self-contained server ZIP, client manifests are unsupported")
	}
	// The manifest knows only Forge's own version.
	forge, _, err := runtimev1.Software{Type: p.sw.Type, Version: p.sw.Version, LoaderVersion: p.sw.LoaderVersion}.Lwjgl3ify()
	if err != nil {
		return &Error{Reason: agentv1.ReasonModpackIncompatible, Err: err}
	}
	if m.MinecraftVersion != p.sw.Version || !strings.EqualFold(m.Modloader, string(p.sw.Type)) || m.ModloaderVersion != forge {
		return modpackError(agentv1.ReasonModpackIncompatible, f.Name, "server pack requires Minecraft %q, %q loader %q", m.MinecraftVersion, m.Modloader, m.ModloaderVersion)
	}
	return nil
}

func (p *Plan) readServerZip(ctx context.Context, r io.ReaderAt, size int64, owned func(string) bool) error {
	invalid := func(err error) error { return &Error{Reason: agentv1.ReasonModpackInvalid, Err: err} }
	files, root, err := p.serverEntries(ctx, r, size)
	if err != nil {
		return invalid(err)
	}
	p.embedded, p.Settings = map[string]*zip.File{}, new(Settings)
	p.LoaderVersion = p.sw.LoaderVersion
	seen := map[string]bool{}
	var expanded uint64
	lwjgl3ify := ""
	buf := make([]byte, 32<<10)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := strings.TrimPrefix(f.Name, root)
		if skippedEntry(f, name) {
			continue
		}
		if name == "manifest.json" {
			if seen[name] {
				return invalid(errors.New("duplicate server manifest"))
			}
			seen[name] = true
			if err := p.checkServerManifest(ctx, f, buf); err != nil {
				return err
			}
			continue
		}
		if name == settingsFile && !mrpack.Excluded(name, p.exclude) {
			if err := p.readSettings(ctx, f, seen[name], buf); err != nil {
				return invalid(err)
			}
			seen[name] = true
			continue
		}
		if name == mrpack.IndexName {
			return invalid(errors.New("expected a self-contained server ZIP, not a client export or Modrinth index"))
		}
		if !serverContent(name) || mrpack.Excluded(name, p.exclude) {
			continue
		}
		for part := range strings.SplitSeq(name, "/") {
			if len(part) > 255 {
				return invalid(fmt.Errorf("server ZIP path %q has a component over 255 bytes", name))
			}
		}
		if seen[name] {
			return invalid(fmt.Errorf("duplicate server ZIP path %q", name))
		}
		seen[name] = true
		if owned != nil && owned(name) {
			return modpackError(agentv1.ReasonModpackConflict, name, "is installed by an addon")
		}
		if f.UncompressedSize64 > mrpack.MaxFileBytes || expanded+f.UncompressedSize64 > 8<<30 {
			return invalid(errors.New("server ZIP exceeds expanded size limits"))
		}
		expanded += f.UncompressedSize64
		version, err := p.addServerFile(ctx, f, name, buf)
		if err == nil && version != "" && lwjgl3ify != "" {
			err = errors.New("server ZIP has more than one lwjgl3ify")
		}
		if err != nil {
			return invalid(err)
		}
		lwjgl3ify = cmp.Or(lwjgl3ify, version)
	}
	if len(p.files) == 0 {
		return invalid(errors.New("server ZIP needs bundled mods/*.jar files, installer scripts are not run"))
	}
	for name := range seen {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if seen[dir] {
				return invalid(fmt.Errorf("server ZIP path %q is also a directory", dir))
			}
		}
	}
	p.ServerFiles, p.Overrides = len(p.files), len(p.overrides)
	return p.checkLauncher(lwjgl3ify)
}

// addServerFile adds a mod JAR to the plan's files and anything else to its
// overrides, reading it whole so a corrupt entry fails before installation. It
// returns the version of lwjgl3ify that the JAR is, if any.
func (p *Plan) addServerFile(ctx context.Context, f *zip.File, name string, buf []byte) (string, error) {
	if !strings.HasPrefix(name, "mods/") || !strings.HasSuffix(strings.ToLower(name), ".jar") {
		if len(p.overrides) >= mrpack.MaxOverrides {
			return "", errors.New("too many server ZIP overrides")
		}
		if err := readEntry(ctx, f, io.Discard, buf); err != nil {
			return "", err
		}
		p.overrides = append(p.overrides, override{rel: name, f: f})
		return "", nil
	}
	if len(p.files) >= mrpack.MaxFiles || f.UncompressedSize64 == 0 {
		return "", errors.New("empty mod or too many mods in server ZIP")
	}
	h := sha512.New()
	launcher := &finder{want: lwjgl3ifyClasses}
	if err := readEntry(ctx, f, io.MultiWriter(h, launcher), buf); err != nil {
		return "", err
	}
	p.files = append(p.files, mrpack.File{Path: name, SHA512: hex.EncodeToString(h.Sum(nil)), Size: int64(f.UncompressedSize64)})
	p.embedded[name] = f
	if !launcher.found || p.sw.Type != runtimev1.SoftwareForge || p.sw.Version != "1.7.10" {
		return "", nil
	}
	return lwjgl3ifyVersion(ctx, f, buf)
}

func readEntry(ctx context.Context, f *zip.File, w io.Writer, buf []byte) error {
	src, err := f.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := src.Read(buf)
		if n > 0 {
			if _, e := w.Write(buf[:n]); e != nil {
				return e
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", f.Name, err)
		}
	}
}

func (s *Syncer) stageJar(ctx context.Context, zf *zip.File, sum fetch.Checksum) error {
	root := s.Dir.Root()
	cached := s.cachePath(sum)
	f, name, err := s.Dir.CreateTemp(cacheDir, ".jar-")
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(name) }()
	h := sum.New()
	err = readEntry(ctx, zf, io.MultiWriter(f, h), make([]byte, 32<<10))
	if err == nil && !sum.Matches(h.Sum(nil)) {
		err = modpackError(agentv1.ReasonModpackChecksumMismatch, zf.Name, "server ZIP changed during staging")
	}
	if err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return s.Dir.Update(func() error { return root.Rename(name, cached) })
}
