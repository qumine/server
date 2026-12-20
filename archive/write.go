package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
)

// writeFile writes a regular file, reading at most limit bytes of content
// (zip entries open their own), and returns how many it wrote.
func writeFile(ctx context.Context, root *os.Root, name string, e *entry, content io.Reader, limit int64, buf []byte) (int64, error) {
	if content == nil {
		rc, err := e.open()
		if err != nil {
			return 0, err
		}
		defer rc.Close()
		content = rc
	}
	const flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	out, err := root.OpenFile(name, flags, fileMode(e.mode))
	if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.EISDIR) {
		if err := removeExisting(root, name); err != nil {
			return 0, err
		}
		out, err = root.OpenFile(name, flags, fileMode(e.mode))
	}
	if err != nil {
		return 0, err
	}
	// Hide File.ReadFrom so each entry uses the same extraction buffer.
	n, err := io.CopyBuffer(struct{ io.Writer }{out}, io.LimitReader(ctxReader{ctx, content}, limit), buf)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, fmt.Errorf("extracting %s: %w", name, err)
	}
	if !e.mtime.IsZero() {
		_ = root.Chtimes(name, e.mtime, e.mtime)
	}
	return n, nil
}

func fileMode(m fs.FileMode) fs.FileMode {
	perm := m.Perm() & 0o755
	return perm | 0o600 // always readable and writable by the server
}

// checkSymlink accepts relative targets that stay inside the root when
// resolved from the link's directory. Parents of every entry are real
// directories (mkdirNoFollow), so walking the target lexically is exact up
// to the first component that is itself a link of the archive; after one,
// ".." is refused because it would climb from wherever that link points.
func checkSymlink(name, target string, links map[string]bool) error {
	bad := func(why string) error {
		return fmt.Errorf("%w: symlink %s -> %s %s", errUnsafe, name, target, why)
	}
	if target == "" || strings.ContainsRune(target, 0) || len(target) > 4096 {
		return bad("has an invalid target")
	}
	if strings.HasPrefix(target, "/") || strings.Contains(target, `\`) || driveLetter.MatchString(strings.SplitN(target, "/", 2)[0]) {
		return bad("points out of the data directory")
	}
	var cur []string
	if d := path.Dir(name); d != "." {
		cur = strings.Split(d, "/")
	}
	throughLink := false
	for c := range strings.SplitSeq(target, "/") {
		switch c {
		case "", ".":
		case "..":
			if throughLink {
				return bad("climbs out of another symbolic link")
			}
			if len(cur) == 0 {
				return bad("points out of the data directory")
			}
			cur = cur[:len(cur)-1]
		default:
			cur = append(cur, c)
			if links[strings.Join(cur, "/")] {
				throughLink = true
			}
		}
	}
	return nil
}

// mkdirNoFollow creates dir and its parents inside root, refusing to pass
// through symbolic links or non-directories.
func mkdirNoFollow(root *os.Root, dir string) error {
	if dir == "." || dir == "" {
		return nil
	}
	cur := ""
	for p := range strings.SplitSeq(dir, "/") {
		cur = path.Join(cur, p)
		fi, err := root.Lstat(cur)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		case err != nil:
			return err
		case fi.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("%w: %s passes through a symbolic link", errUnsafe, dir)
		case !fi.IsDir():
			return fmt.Errorf("%w: %s is not a directory", errUnsafe, cur)
		}
	}
	return nil
}

func removeExisting(root *os.Root, name string) error {
	fi, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("%w: %s is both a directory and a file", errUnsafe, name)
	}
	return root.Remove(name)
}
