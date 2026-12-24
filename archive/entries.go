package archive

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/qumine/server/zipguard"
)

type entry struct {
	name     string // cleaned, slash-separated, relative
	kind     kind
	linkname string // symlink target (raw) or hard link target (cleaned)
	mode     fs.FileMode
	mtime    time.Time
	open     func() (io.ReadCloser, error) // zip only
}

type kind int

const (
	kindFile kind = iota
	kindDir
	kindSymlink
	kindHardlink
)

// maxZstdWindow bounds the window a zstd frame may declare, which the
// decoder allocates at once, within the agent's 96 MiB memory limit. zstd
// levels up to 19 use at most 8 MiB, --ultra -20 32 MiB.
const maxZstdWindow = 32 << 20

// iterate calls fn for every entry. With content, tar entries get a reader
// for their data; zip entries get nil and use e.open.
func iterate(ctx context.Context, f *os.File, size, maxBytes int64, format Format, content bool, fn func(*entry, io.Reader) error) error {
	if format == FormatZip {
		return iterateZip(ctx, f, size, fn)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	r, err := decompress(bufio.NewReaderSize(f, 1<<20), format)
	if err != nil {
		return err
	}
	defer r.Close()
	return iterateTar(ctx, r, maxBytes, content, fn)
}

func iterateZip(ctx context.Context, f *os.File, size int64, fn func(*entry, io.Reader) error) error {
	if err := zipguard.Check(f, size, maxEntries, maxMetadataBytes); err != nil {
		return fmt.Errorf("%w: %w", errTooLarge, err)
	}
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return fmt.Errorf("reading zip: %w", err)
	}
	for _, zf := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		e, err := zipEntry(zf)
		if err != nil {
			return err
		}
		if e == nil {
			continue
		}
		if err := fn(e, nil); err != nil {
			return err
		}
	}
	return nil
}

// decompress returns the tar stream in r.
func decompress(r io.Reader, format Format) (io.ReadCloser, error) {
	switch format {
	case FormatTarGz:
		gz, err := gzip.NewReader(r)
		if err != nil {
			return nil, fmt.Errorf("reading gzip: %w", err)
		}
		return gz, nil
	case FormatTarZst:
		zr, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true),
			zstd.WithDecoderMaxWindow(maxZstdWindow), zstd.WithDecoderMaxMemory(maxZstdWindow))
		if err != nil {
			return nil, fmt.Errorf("reading zstd: %w", err)
		}
		return zr.IOReadCloser(), nil
	}
	return io.NopCloser(r), nil
}

func iterateTar(ctx context.Context, r io.Reader, maxBytes int64, content bool, fn func(*entry, io.Reader) error) error {
	remaining := maxBytes
	tr := tar.NewReader(ctxReader{ctx, r}) // also while it skips an entry's data
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if errors.Is(err, zstd.ErrWindowSizeExceeded) || errors.Is(err, zstd.ErrDecoderSizeExceeded) {
			return fmt.Errorf("%w: its zstd window is over %d MiB, more than the agent's memory allows (compress without --long, --ultra -21 or -22)",
				errTooLarge, maxZstdWindow>>20)
		}
		if err != nil && !errors.Is(err, tar.ErrInsecurePath) {
			return fmt.Errorf("reading tar: %w", err)
		}
		// Next drains unread payloads, including skipped entries. Charge
		// them on both passes before allowing the next decompression.
		if maxBytes > 0 {
			if h.Size < 0 || h.Size > remaining {
				return fmt.Errorf("%w of %d bytes", errTooLarge, maxBytes)
			}
			remaining -= h.Size
		}
		e, err := tarEntry(h)
		if err != nil {
			return err
		}
		if e == nil {
			continue
		}
		var data io.Reader
		if content {
			data = tr
		}
		if err := fn(e, data); err != nil {
			return err
		}
	}
}

func tarEntry(h *tar.Header) (*entry, error) {
	name, err := cleanName(h.Name)
	if err != nil {
		return nil, err
	}
	if name == "" {
		return nil, nil
	}
	e := &entry{name: name, mode: h.FileInfo().Mode(), mtime: h.ModTime}
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeGNUSparse:
		e.kind = kindFile
	case tar.TypeDir:
		e.kind = kindDir
	case tar.TypeSymlink:
		if len(h.Linkname) > 4096 {
			return nil, fmt.Errorf("%w: symlink %s target too long", errUnsafe, name)
		}
		e.kind, e.linkname = kindSymlink, h.Linkname
	case tar.TypeLink:
		target, err := cleanName(h.Linkname)
		if err != nil || target == "" {
			return nil, fmt.Errorf("%w: hard link %s -> %s", errUnsafe, h.Name, h.Linkname)
		}
		e.kind, e.linkname = kindHardlink, target
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		return nil, fmt.Errorf("%w: %s is a device or FIFO", errUnsafe, h.Name)
	case tar.TypeXGlobalHeader, tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
		return nil, nil
	default:
		return nil, fmt.Errorf("%w: %s has unsupported type %q", errUnsafe, h.Name, h.Typeflag)
	}
	return e, nil
}

func zipEntry(zf *zip.File) (*entry, error) {
	name, err := cleanName(zf.Name)
	if err != nil {
		return nil, err
	}
	if name == "" {
		return nil, nil
	}
	mode := zf.Mode()
	e := &entry{name: name, mode: mode, mtime: zf.Modified, open: zf.Open}
	switch {
	case mode&fs.ModeSymlink != 0:
		rc, err := zf.Open()
		if err != nil {
			return nil, err
		}
		target, err := io.ReadAll(io.LimitReader(rc, 4097))
		rc.Close()
		if err != nil {
			return nil, err
		}
		if len(target) > 4096 {
			return nil, fmt.Errorf("%w: symlink %s target too long", errUnsafe, zf.Name)
		}
		e.kind, e.linkname = kindSymlink, string(target)
	case mode.IsDir() || strings.HasSuffix(zf.Name, "/"):
		e.kind = kindDir
	case mode&(fs.ModeDevice|fs.ModeCharDevice|fs.ModeNamedPipe|fs.ModeSocket|fs.ModeIrregular) != 0:
		return nil, fmt.Errorf("%w: %s is a device or special file", errUnsafe, zf.Name)
	default:
		e.kind = kindFile
	}
	return e, nil
}

var driveLetter = regexp.MustCompile(`^[A-Za-z]:$`)

// cleanName makes an archive path slash-separated and relative, rejecting
// absolute paths, drive letters, ".." and NUL. Backslashes count as
// separators (Windows tools write them). The archive root yields "".
func cleanName(name string) (string, error) {
	n := strings.ReplaceAll(name, `\`, "/")
	if strings.ContainsRune(n, 0) {
		return "", fmt.Errorf("%w: %q contains NUL", errUnsafe, name)
	}
	if strings.HasPrefix(n, "/") {
		return "", fmt.Errorf("%w: %q is absolute", errUnsafe, name)
	}
	var parts []string
	for i, p := range strings.Split(n, "/") {
		switch {
		case p == "" || p == ".":
			continue
		case p == "..":
			return "", fmt.Errorf("%w: %q contains a parent directory component", errUnsafe, name)
		case i == 0 && driveLetter.MatchString(p):
			return "", fmt.Errorf("%w: %q is absolute", errUnsafe, name)
		case len(p) > 255:
			return "", fmt.Errorf("%w: %q has a component longer than 255 bytes", errUnsafe, name)
		}
		parts = append(parts, p)
	}
	out := strings.Join(parts, "/")
	if len(out) > 4096 {
		return "", fmt.Errorf("%w: %q is too long", errUnsafe, name)
	}
	return out, nil
}
