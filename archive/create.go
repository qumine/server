package archive

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/qumine/server/datadir"
)

// Caches the runtime recreates, scratch space, lock files and unfinished
// uploads are not backed up.
var excludedTop = map[string]bool{
	"logs":          true,
	"cache":         true,
	"libraries":     true,
	"versions":      true,
	"crash-reports": true,
	"lost+found":    true,
}

// excludedDirs are left out with everything under them: scratch space and
// caches Paper and the mod loaders rebuild (Fabric's remapped game and
// extracted jar-in-jar mods, Quilt remaps and transforms, NeoForge's extracted jar-in-jar files).
var excludedDirs = []string{
	datadir.Tmp,
	"plugins/.paper-remapped",
	".fabric/remappedJars",
	".fabric/processedMods",
	".cache/quilt_loader/remappedJars",
	".cache/quilt_loader/transform-cache-server",
	".cache/jij",
}

// excluded reports whether a path relative to the data directory is left
// out of backups.
func excluded(name string, isDir bool) bool {
	top, _, _ := strings.Cut(name, "/")
	if excludedTop[top] {
		return true
	}
	for _, dir := range excludedDirs {
		if name == dir || strings.HasPrefix(name, dir+"/") {
			return true
		}
	}
	return !isDir && (strings.HasSuffix(name, ".lock") || datadir.IsUploadTemp(path.Base(name)))
}

type backupWriter struct {
	*tar.Writer
	budget archiveBudget
}

func (w *backupWriter) WriteHeader(h *tar.Header) error {
	if err := w.budget.add(strings.TrimSuffix(h.Name, "/"), h.Linkname); err != nil {
		return err
	}
	return w.Writer.WriteHeader(h)
}

// Create is CreateLogged without a log.
func Create(ctx context.Context, dir string, w io.Writer) error {
	return CreateLogged(ctx, dir, w, slog.New(slog.DiscardHandler))
}

// CreateLogged writes dir to w as a tar.zst stream. Symbolic links are
// stored, never followed, and log names those left out because Extract would
// refuse the whole archive. Sockets, devices and FIFOs are skipped.
func CreateLogged(ctx context.Context, dir string, w io.Writer, log *slog.Logger) error {
	return CreateFrozen(ctx, dir, w, log, nil)
}

// CreateFrozen is CreateLogged with what is in frozen, unless it is nil, as
// it was when Freeze read it.
func CreateFrozen(ctx context.Context, dir string, w io.Writer, log *slog.Logger, frozen *Frozen) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	zw, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(2), zstd.WithLowerEncoderMem(true))
	if err != nil {
		return err
	}
	tw := &backupWriter{Writer: tar.NewWriter(zw)}
	buf := make([]byte, 32<<10)
	var links []*tar.Header
	written := map[string]bool{}

	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if name == "." {
			return err
		}
		if err != nil {
			return unlessGone(err)
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if excluded(name, d.IsDir()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if frozen.holds(name) {
			written[name] = true
			found, err := frozen.write(ctx, tw, name, buf)
			if err != nil {
				return err
			}
			links = append(links, found...)
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		switch t := d.Type(); {
		case t.IsDir():
			fi, err := d.Info()
			if err != nil {
				return unlessGone(err)
			}
			return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: int64(fi.Mode().Perm()),
				ModTime: fi.ModTime(), Format: tar.FormatPAX})
		case t&fs.ModeSymlink != 0:
			target, err := root.Readlink(name)
			if err != nil {
				return unlessGone(err)
			}
			fi, err := d.Info()
			if err != nil {
				return unlessGone(err)
			}
			links = append(links, linkHeader(name, target, fi.ModTime()))
			return nil
		case t.IsRegular():
			if err := addFile(ctx, root, tw, name, buf); err != nil {
				return fmt.Errorf("archiving %s: %w", name, err)
			}
			return nil
		default:
			return nil // sockets, devices, FIFOs
		}
	})
	if err == nil && frozen != nil {
		for _, name := range frozen.paths { // one that is gone since it was read
			if !written[name] && err == nil {
				var found []*tar.Header
				found, err = frozen.write(ctx, tw, name, buf)
				links = append(links, found...)
			}
		}
	}
	if err == nil {
		err = addLinks(tw, links, log)
	}
	if err != nil {
		zw.Close()
		return err
	}
	if err := tw.Close(); err != nil {
		zw.Close()
		return err
	}
	return zw.Close()
}

func linkHeader(name, target string, mtime time.Time) *tar.Header {
	return &tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target, Mode: 0o777, ModTime: mtime, Format: tar.FormatPAX}
}

// addLinks writes the links a restore accepts. They come last, because that
// depends on every other link in the archive.
func addLinks(tw *backupWriter, links []*tar.Header, log *slog.Logger) error {
	names := make(map[string]bool, len(links))
	for _, h := range links {
		names[h.Name] = true
	}
	for _, h := range links {
		if err := checkSymlink(h.Name, h.Linkname, names); err != nil {
			log.Warn("left a symbolic link out of the backup, since a restore would refuse the archive with it", "path", h.Name, "err", err)
			continue
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
	}
	return nil
}

// unlessGone drops the error of reading an entry that a running server
// removed after it was listed.
func unlessGone(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// addFile opens the file non-blocking and checks it is still regular, so a
// file swapped for a FIFO cannot hang the backup. A file that shrinks while
// it is read is padded with zeros; one that grows is cut.
func addFile(ctx context.Context, root *os.Root, tw *backupWriter, name string, buf []byte) error {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return unlessGone(err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return nil
	}
	size := fi.Size()
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: size,
		Mode: int64(fi.Mode().Perm()), ModTime: fi.ModTime(), Format: tar.FormatPAX}); err != nil {
		return err
	}
	n, err := io.CopyBuffer(tw, io.LimitReader(ctxReader{ctx, f}, size), buf)
	if err == nil && n < size {
		_, err = io.CopyBuffer(tw, io.LimitReader(ctxReader{ctx, zeroReader{}}, size-n), buf)
	}
	return err
}

// ctxReader fails once ctx is done, so a copy stops between chunks.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
