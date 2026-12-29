package archive

import (
	"archive/tar"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Frozen are the contents of some folders as they were when Freeze read them.
// CreateFrozen archives these instead of what the folders hold by then.
type Frozen struct {
	folders []string // also those that didn't exist
	entries []frozenEntry
	spool   *os.File
}

type frozenEntry struct {
	name         string
	mode         fs.FileMode
	mtime        time.Time
	offset, size int64
}

// unsteadyReads is how often a file is read that changes meanwhile.
const unsteadyReads = 5

// Freeze copies the files in folders to spool, those written last first,
// since the same files are the likeliest to be written again. Their parents
// must be real folders. A folder that is a symbolic link itself is left to
// CreateFrozen's usual walk. A file that is gone
// by the time it is read is left out: check it with Has.
func Freeze(ctx context.Context, dir string, folders []string, spool *os.File) (*Frozen, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	z := &Frozen{spool: spool}
	for _, folder := range folders {
		fi, err := root.Lstat(folder)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err == nil && !fi.IsDir() {
			continue
		}
		z.folders = append(z.folders, folder)
		if err != nil {
			continue
		}
		err = fs.WalkDir(root.FS(), folder, func(name string, d fs.DirEntry, err error) error {
			if err != nil {
				return unlessGone(err)
			}
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if !d.IsDir() && !d.Type().IsRegular() || excluded(name, d.IsDir()) {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return unlessGone(err)
			}
			z.entries = append(z.entries, frozenEntry{name: name, mode: fi.Mode(), mtime: fi.ModTime()})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(z.entries, func(a, b frozenEntry) int { return b.mtime.Compare(a.mtime) })
	var offset int64
	buf := make([]byte, 32<<10)
	kept := z.entries[:0]
	for _, e := range z.entries {
		if !e.mode.IsDir() {
			e.offset = offset
			if err := e.read(ctx, root, spool, buf); errors.Is(err, fs.ErrNotExist) {
				continue
			} else if err != nil {
				return nil, fmt.Errorf("reading %s: %w", e.name, err)
			}
			offset += e.size
		}
		kept = append(kept, e)
	}
	z.entries = kept
	slices.SortFunc(z.entries, func(a, b frozenEntry) int { return cmp.Compare(a.name, b.name) })
	return z, nil
}

// read copies the file to spool at e.offset, again if it changed meanwhile.
func (e *frozenEntry) read(ctx context.Context, root *os.Root, spool *os.File, buf []byte) error {
	for range unsteadyReads {
		steady, err := e.readOnce(ctx, root, spool, buf)
		if err != nil || steady {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return errors.New("it keeps changing")
}

func (e *frozenEntry) readOnce(ctx context.Context, root *os.Root, spool *os.File, buf []byte) (steady bool, err error) {
	f, err := root.OpenFile(e.name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !before.Mode().IsRegular() {
		return false, errors.New("it is no longer a regular file")
	}
	e.mode, e.mtime = before.Mode(), before.ModTime()
	e.size, err = io.CopyBuffer(io.NewOffsetWriter(spool, e.offset), io.LimitReader(ctxReader{ctx, f}, math.MaxInt64-1), buf)
	if err != nil {
		return false, err
	}
	after, err := f.Stat()
	if err != nil {
		return false, err
	}
	return e.size == after.Size() && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime()), nil
}

// Has reports whether the file was read.
func (z *Frozen) Has(name string) bool {
	_, ok := slices.BinarySearchFunc(z.entries, name, func(e frozenEntry, name string) int { return cmp.Compare(e.name, name) })
	return ok
}

// NewerThan returns a file that was written after t.
func (z *Frozen) NewerThan(t time.Time) (string, bool) {
	i := slices.IndexFunc(z.entries, func(e frozenEntry) bool { return !e.mode.IsDir() && e.mtime.After(t) })
	if i < 0 {
		return "", false
	}
	return z.entries[i].name, true
}

// holds reports whether name is one of the folders.
func (z *Frozen) holds(name string) bool { return z != nil && slices.Contains(z.folders, name) }

// write archives folder and everything in it. A folder that didn't exist
// when the others were read isn't archived.
func (z *Frozen) write(ctx context.Context, tw *backupWriter, folder string, buf []byte) error {
	for _, e := range z.entries {
		if e.name != folder && !strings.HasPrefix(e.name, folder+"/") {
			continue
		}
		h := &tar.Header{Typeflag: tar.TypeReg, Name: e.name, Size: e.size, Mode: int64(e.mode.Perm()), ModTime: e.mtime, Format: tar.FormatPAX}
		if e.mode.IsDir() {
			h.Typeflag, h.Name = tar.TypeDir, e.name+"/"
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if n, err := io.CopyBuffer(tw, ctxReader{ctx, io.NewSectionReader(z.spool, e.offset, e.size)}, buf); err != nil {
			return fmt.Errorf("archiving %s: %w", e.name, err)
		} else if n < e.size {
			return fmt.Errorf("archiving %s: %w", e.name, io.ErrUnexpectedEOF)
		}
	}
	return nil
}
