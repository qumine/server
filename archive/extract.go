// Package archive creates backup archives (.tar.zst) and extracts restore
// and bootstrap archives (.zip, .tar.gz, .tar.zst, .tar) safely.
package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
)

type Format string

const (
	FormatZip    Format = "zip"
	FormatTarGz  Format = "tar.gz"
	FormatTarZst Format = "tar.zst"
	FormatTar    Format = "tar"
)

var (
	errTooLarge      = errors.New("archive exceeds the size limit")
	errUnsafe        = errors.New("unsafe archive entry")
	errUnknownFormat = errors.New("unknown archive format (expected zip, tar.gz, tar.zst or tar)")
)

// maxEntries bounds the number of entries, so an archive of empty files
// cannot exhaust the volume's inodes.
const maxEntries = 1 << 20

// A file count alone does not bound the names and link targets held for
// layout detection, or a ZIP directory loaded by archive/zip.
const maxMetadataBytes = 64 << 20

func detect(r io.ReaderAt) (Format, error) {
	head := make([]byte, 512)
	n, err := r.ReadAt(head, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	head = head[:n]
	switch {
	case bytes.HasPrefix(head, []byte("PK\x03\x04")), bytes.HasPrefix(head, []byte("PK\x05\x06")):
		return FormatZip, nil
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		return FormatTarGz, nil
	case bytes.HasPrefix(head, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		return FormatTarZst, nil
	case len(head) >= 262 && string(head[257:262]) == "ustar":
		return FormatTar, nil
	}
	return "", errUnknownFormat
}

type Options struct {
	// MaxBytes caps the total size of extracted file contents (0: none).
	MaxBytes int64
}

// Count the same metadata when saving and restoring. A backup over
// either budget would be unusable on the next restore.
type archiveBudget struct {
	entries, metadata int
}

func (b *archiveBudget) add(name, link string) error {
	b.entries++
	if b.entries > maxEntries {
		return fmt.Errorf("%w: more than %d entries", errTooLarge, maxEntries)
	}
	b.metadata += len(name) + len(link)
	if b.metadata > maxMetadataBytes {
		return fmt.Errorf("%w: archive names and link targets exceed %d bytes", errTooLarge, maxMetadataBytes)
	}
	return nil
}

type Result struct {
	Format Format
	Files  int
	Bytes  int64
	Layout string // how the top level was mapped, for logs
}

// Extract extracts the archive in f into dst, which should be empty.
// Entries that would escape dst, links pointing out of it and special files
// are rejected. On error, the caller cleans up what was extracted.
func Extract(ctx context.Context, f *os.File, dst string, opts Options) (Result, error) {
	st, err := f.Stat()
	if err != nil {
		return Result{}, err
	}
	format, err := detect(f)
	if err != nil {
		return Result{}, err
	}
	res := Result{Format: format}

	// Pass 1 checks every name and symlink target and picks the layout
	// before anything is written. Writes through a link and hard links are
	// checked against what pass 2 wrote.
	var names []entryInfo
	var budget archiveBudget
	err = iterate(ctx, f, st.Size(), opts.MaxBytes, format, false, func(e *entry, _ io.Reader) error {
		if err := budget.add(e.name, e.linkname); err != nil {
			return err
		}
		names = append(names, entryInfo{name: e.name, kind: e.kind, linkname: e.linkname})
		return nil
	})
	if err != nil {
		return res, err
	}
	m := decideLayout(names)
	res.Layout = m.String()
	links := map[string]bool{}
	// Only track names used as hard-link targets. The restore directory
	// can already contain agent files that did not come from this archive.
	targets := map[string]bool{}
	for _, e := range names {
		switch e.kind {
		case kindSymlink:
			if n, ok := m.apply(e.name); ok {
				links[n] = true
			}
		case kindHardlink:
			if n, ok := m.apply(e.linkname); ok {
				targets[n] = false
			}
		}
	}
	for _, e := range names {
		if n, ok := m.apply(e.name); ok && e.kind == kindSymlink {
			if err := checkSymlink(n, e.linkname, links); err != nil {
				return res, err
			}
		}
	}

	root, err := os.OpenRoot(dst)
	if err != nil {
		return res, err
	}
	defer root.Close()

	var total int64
	buf := make([]byte, 32<<10)
	err = iterate(ctx, f, st.Size(), opts.MaxBytes, format, true, func(e *entry, content io.Reader) error {
		name, ok := m.apply(e.name)
		if !ok {
			return nil
		}
		switch e.kind {
		case kindDir:
			return mkdirNoFollow(root, name)
		case kindFile:
			if err := mkdirNoFollow(root, path.Dir(name)); err != nil {
				return err
			}
			limit := int64(math.MaxInt64)
			if opts.MaxBytes > 0 && opts.MaxBytes-total < math.MaxInt64 {
				limit = opts.MaxBytes - total + 1 // one byte over shows an oversized file
			}
			n, err := writeFile(ctx, root, name, e, content, limit, buf)
			total += n
			if err != nil {
				return err
			}
			if opts.MaxBytes > 0 && total > opts.MaxBytes {
				return fmt.Errorf("%w of %d bytes", errTooLarge, opts.MaxBytes)
			}
		case kindSymlink:
			if err := mkdirNoFollow(root, path.Dir(name)); err != nil {
				return err
			}
			if err := removeExisting(root, name); err != nil {
				return err
			}
			return root.Symlink(e.linkname, name)
		case kindHardlink:
			target, ok := m.apply(e.linkname)
			if !ok {
				return fmt.Errorf("%w: hard link %s points to a skipped entry", errUnsafe, e.name)
			}
			fi, err := root.Lstat(target)
			if err != nil || !fi.Mode().IsRegular() || !targets[target] {
				return fmt.Errorf("%w: hard link %s must point to a regular file in the archive", errUnsafe, e.name)
			}
			if err := mkdirNoFollow(root, path.Dir(name)); err != nil {
				return err
			}
			if err := removeExisting(root, name); err != nil {
				return err
			}
			if err := root.Link(target, name); err != nil {
				return err
			}
		}
		if _, wanted := targets[name]; wanted {
			targets[name] = true
		}
		res.Files++
		return nil
	})
	res.Bytes = total
	return res, err
}
