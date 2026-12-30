package archive

import (
	"archive/tar"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"math"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Frozen are the contents of some folders and files as they were when Freeze
// read them. CreateFrozen archives these instead of what is there by then.
type Frozen struct {
	paths   []string // also those that didn't exist
	entries []frozenEntry
	gone    []string // listed, but no longer there to be read
	spool   *os.File
}

type frozenEntry struct {
	name         string
	link         string // target of a symbolic link
	mode         fs.FileMode
	mtime        time.Time
	inode        uint64
	previous     Version // of name + PreviousSuffix, right after the file was read
	offset, size int64
}

// PreviousSuffix is what the game adds to the name of a .dat file when it
// puts a new version in its place.
const PreviousSuffix = "_old"

// Version tells one version of a file from the next, if a program replaces
// the file instead of writing into it. A new name doesn't change it.
type Version struct {
	inode    uint64
	modified int64
}

// VersionOf returns the version of the file that fi describes.
func VersionOf(fi fs.FileInfo) Version {
	v := Version{modified: fi.ModTime().UnixNano()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		v.inode = st.Ino
	}
	return v
}

// unsteadyReads is how often a file is read that changes meanwhile.
const unsteadyReads = 5

// Freeze copies the files at paths, and in folders there, to spool. Those
// written last come first, since they are the likeliest to be written again.
// No path may lead through a symbolic link. Links in a folder are kept as
// links. A file that is gone by the time it is read is left out: see Gone.
func Freeze(ctx context.Context, dir string, paths []string, spool *os.File) (*Frozen, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	z := &Frozen{spool: spool, paths: paths}
	for _, start := range paths {
		err := fs.WalkDir(root.FS(), start, func(name string, d fs.DirEntry, err error) error {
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
			fi, err := d.Info()
			if err != nil {
				return unlessGone(err)
			}
			e := frozenEntry{name: name, mode: fi.Mode(), mtime: fi.ModTime()}
			switch t := d.Type(); {
			case t&fs.ModeSymlink != 0:
				if e.link, err = root.Readlink(name); err != nil {
					return unlessGone(err)
				}
			case !t.IsDir() && !t.IsRegular():
				return nil
			}
			z.entries = append(z.entries, e)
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
		if e.mode.IsRegular() {
			e.offset = offset
			if err := e.read(ctx, root, spool, buf); errors.Is(err, fs.ErrNotExist) {
				z.gone = append(z.gone, e.name)
				continue
			} else if err != nil {
				return nil, fmt.Errorf("reading %s: %w", e.name, err)
			}
			if strings.HasSuffix(e.name, ".dat") {
				if fi, err := root.Lstat(e.name + PreviousSuffix); err == nil {
					e.previous = VersionOf(fi)
				}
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
	e.mode, e.mtime, e.inode = before.Mode(), before.ModTime(), VersionOf(before).inode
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

// Version returns the version of the file that was read, if it was.
func (z *Frozen) Version(name string) (Version, bool) {
	i, ok := slices.BinarySearchFunc(z.entries, name, func(e frozenEntry, name string) int { return cmp.Compare(e.name, name) })
	if !ok || !z.entries[i].mode.IsRegular() {
		return Version{}, false
	}
	return Version{inode: z.entries[i].inode, modified: z.entries[i].mtime.UnixNano()}, true
}

// Previous returns the previous version of a .dat file, as it was right after
// the file was read, not when the folder was listed. It is zero without one.
func (z *Frozen) Previous(name string) Version {
	i, ok := slices.BinarySearchFunc(z.entries, name, func(e frozenEntry, name string) int { return cmp.Compare(e.name, name) })
	if !ok {
		return Version{}
	}
	return z.entries[i].previous
}

// Gone returns the files that disappeared before they could be read.
func (z *Frozen) Gone() []string { return z.gone }

// Files returns the names of the files that were read, and when each was
// written.
func (z *Frozen) Files() iter.Seq2[string, time.Time] {
	return func(yield func(string, time.Time) bool) {
		for _, e := range z.entries {
			if e.mode.IsRegular() && !yield(e.name, e.mtime) {
				return
			}
		}
	}
}

// holds reports whether name is one of the paths.
func (z *Frozen) holds(name string) bool { return z != nil && slices.Contains(z.paths, name) }

// write archives what was at one of the paths, and returns the links there. A
// path that didn't exist when the others were read isn't archived.
func (z *Frozen) write(ctx context.Context, tw *backupWriter, start string, buf []byte) (links []*tar.Header, err error) {
	for _, e := range z.entries {
		if e.name != start && !strings.HasPrefix(e.name, start+"/") {
			continue
		}
		if e.link != "" {
			links = append(links, linkHeader(e.name, e.link, e.mtime))
			continue
		}
		h := &tar.Header{Typeflag: tar.TypeReg, Name: e.name, Size: e.size, Mode: int64(e.mode.Perm()), ModTime: e.mtime, Format: tar.FormatPAX}
		if e.mode.IsDir() {
			h.Typeflag, h.Name = tar.TypeDir, e.name+"/"
		}
		if err := tw.WriteHeader(h); err != nil {
			return nil, err
		}
		if n, err := io.CopyBuffer(tw, ctxReader{ctx, io.NewSectionReader(z.spool, e.offset, e.size)}, buf); err != nil {
			return nil, fmt.Errorf("archiving %s: %w", e.name, err)
		} else if n < e.size {
			return nil, fmt.Errorf("archiving %s: %w", e.name, io.ErrUnexpectedEOF)
		}
	}
	return links, nil
}
