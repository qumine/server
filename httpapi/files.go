package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/addons"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/modpack"
)

// cleanFilePath validates a path relative to the data directory; "" is
// the directory itself.
func cleanFilePath(p string) (string, error) {
	if p == "" {
		return ".", nil
	}
	if strings.HasPrefix(p, "/") {
		return "", errors.New("absolute paths are not allowed")
	}
	p = strings.TrimSuffix(p, "/")
	if strings.ContainsAny(p, "\x00\\") {
		return "", errors.New("path contains NUL or a backslash")
	}
	for seg := range strings.SplitSeq(p, "/") {
		switch seg {
		case "":
			return "", errors.New("path contains an empty segment")
		case ".", "..":
			return "", errors.New(`path must not contain "." or ".." segments`)
		}
	}
	return p, nil
}

func fileError(w http.ResponseWriter, err error) {
	pe, isPath := errors.AsType[*os.PathError](err)
	switch {
	case errors.Is(err, datadir.ErrAgentOwned):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, datadir.ErrFrozen):
		writeError(w, http.StatusConflict, "the data directory is being prepared or holds an unfinished restore, try again once the server starts")
	case errors.Is(err, fs.ErrNotExist):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, fs.ErrPermission):
		writeError(w, http.StatusForbidden, "permission denied")
	case errors.Is(err, syscall.ENOTEMPTY):
		writeError(w, http.StatusConflict, "directory is not empty")
	case errors.Is(err, syscall.EEXIST):
		writeError(w, http.StatusConflict, "already exists")
	// rename(2) moving a directory into itself.
	case errors.Is(err, syscall.EINVAL):
		writeError(w, http.StatusConflict, "can't move a folder into itself")
	case errors.Is(err, syscall.EISDIR):
		writeError(w, http.StatusConflict, "is a directory")
	case errors.Is(err, syscall.ENOTDIR):
		writeError(w, http.StatusConflict, "a parent is not a directory")
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		writeError(w, http.StatusRequestEntityTooLarge, err.Error())
	// os.Root's escape error is unexported; its text is all there is.
	case isPath && strings.Contains(pe.Err.Error(), "escapes"):
		writeError(w, http.StatusBadRequest, "path escapes the data directory")
	case errors.Is(err, syscall.ENAMETOOLONG):
		writeError(w, http.StatusBadRequest, "a file or folder name is too long")
	case errors.Is(err, syscall.ELOOP):
		writeError(w, http.StatusBadRequest, "too many levels of symbolic links")
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) getFile(w http.ResponseWriter, r *http.Request) {
	name, err := cleanFilePath(r.PathValue("path"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	q := r.URL.Query()
	if q.Has("archive") && q.Get("archive") != "zip" {
		writeError(w, http.StatusBadRequest, `archive must be "zip"`)
		return
	}
	// A FIFO would block the open until a writer comes; the descriptor's
	// type is checked below. Opening a socket fails (ENXIO on Linux).
	f, err := s.Data.Root().OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if fi, serr := s.Data.Root().Stat(name); serr == nil && !fi.Mode().IsRegular() && !fi.IsDir() {
			writeError(w, http.StatusConflict, "not a regular file")
			return
		}
		fileError(w, err)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		fileError(w, err)
		return
	}
	w = streamWriter{w, http.NewResponseController(w)}
	if q.Has("archive") && (fi.IsDir() || fi.Mode().IsRegular()) {
		s.archive(w, r, name, f, fi)
		return
	}
	if fi.IsDir() {
		entries, err := f.ReadDir(-1)
		if err != nil {
			fileError(w, err)
			return
		}
		managed := s.managed()
		out := make([]agentv1.FileInfo, 0, len(entries))
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				continue
			}
			out = append(out, agentv1.FileInfo{Name: e.Name(), Size: info.Size(), ModTime: info.ModTime().UTC(),
				Dir: e.IsDir(), Symlink: e.Type()&fs.ModeSymlink != 0, Managed: managed[path.Join(name, e.Name())]})
		}
		slices.SortFunc(out, func(a, b agentv1.FileInfo) int { return strings.Compare(a.Name, b.Name) })
		writeJSON(w, http.StatusOK, out)
		return
	}
	if !fi.Mode().IsRegular() {
		writeError(w, http.StatusConflict, "not a regular file")
		return
	}
	if fi.Size() <= agentv1.MaxHashedFile {
		tag, err := hashFile(f)
		if err == nil {
			_, err = f.Seek(0, io.SeekStart)
		}
		if err != nil {
			fileError(w, err)
			return
		}
		if tag != "" {
			w.Header().Set("ETag", `"`+tag+`"`)
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, path.Base(name), fi.ModTime(), f)
}

// hashFile returns the hex SHA-256 of what r holds, or "" when that is
// more than MaxHashedFile bytes.
func hashFile(r io.Reader) (string, error) {
	h := sha256.New()
	n, err := io.CopyN(h, r, agentv1.MaxHashedFile+1)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if n > agentv1.MaxHashedFile {
		return "", nil
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

var errPrecondition = errors.New("precondition failed")

// precondition checks a PUT's ifMatch or ifNoneMatch against what is at
// name now; it runs under the volume's write lock.
func (s *Server) precondition(name, ifMatch string, ifNoneMatch bool) error {
	if ifNoneMatch {
		if _, err := s.Data.Root().Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			return errPrecondition
		}
		return nil
	}
	if ifMatch == "" {
		return nil
	}
	f, size, err := datadir.OpenRegular(s.Data.Root(), name)
	if err != nil {
		return errPrecondition
	}
	defer f.Close()
	if size > agentv1.MaxHashedFile {
		return errPrecondition
	}
	if tag, err := hashFile(f); err != nil || tag != ifMatch {
		return errPrecondition
	}
	return nil
}

func isLowerHex(v string, n int) bool {
	if len(v) != n {
		return false
	}
	for _, c := range v {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Large uploads have no ETag. For a chunked upload, one extra byte
// distinguishes an exact-limit file from one that needs no more hashing.
func copyUpload(dst io.Writer, r *http.Request) (string, error) {
	if r.ContentLength > agentv1.MaxHashedFile {
		_, err := io.Copy(dst, r.Body)
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(dst, io.LimitReader(io.TeeReader(r.Body, h), agentv1.MaxHashedFile+1))
	if err != nil {
		return "", err
	}
	if n > agentv1.MaxHashedFile {
		_, err = io.Copy(dst, r.Body)
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Server) putFile(w http.ResponseWriter, r *http.Request) {
	name, err := cleanFilePath(r.PathValue("path"))
	if err != nil || name == "." {
		writeError(w, http.StatusBadRequest, "a file path is required")
		return
	}
	q := r.URL.Query()
	ifMatch, ifNoneMatch := q.Get("ifMatch"), q.Has("ifNoneMatch")
	switch {
	case q.Has("ifMatch") && ifNoneMatch:
		writeError(w, http.StatusBadRequest, "ifMatch and ifNoneMatch exclude each other")
		return
	case q.Has("ifMatch") && !isLowerHex(ifMatch, 2*sha256.Size):
		writeError(w, http.StatusBadRequest, "ifMatch must be 64 lowercase hex digits")
		return
	case ifNoneMatch && q.Get("ifNoneMatch") != "*":
		writeError(w, http.StatusBadRequest, `ifNoneMatch must be "*"`)
		return
	}
	// Keep network I/O outside the volume lock. Check admission at both
	// mutations because the destination can change during a long upload.
	dir := path.Dir(name)
	tmp := path.Join(dir, datadir.UploadTemp(path.Base(name)))
	var f *os.File
	err = s.Data.Update(func() error {
		if err := s.admit(name); err != nil {
			return err
		}
		fi, err := s.Data.Root().Stat(name)
		if errors.Is(err, syscall.ENAMETOOLONG) {
			return err // before the upload, not at its rename
		}
		if err == nil && fi.IsDir() && !ifNoneMatch {
			return syscall.EISDIR
		}
		if dir != "." {
			if err := s.Data.Root().MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		f, err = s.Data.Root().OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		return err
	})
	if err != nil {
		fileError(w, err)
		return
	}
	tag, err := copyUpload(f, r)
	if err == nil {
		err = f.Sync() // a power loss after the rename must not leave a short file
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = s.Data.Root().Remove(tmp)
		fileError(w, fmt.Errorf("writing file: %w", err))
		return
	}
	if s.beforeUpdate != nil {
		s.beforeUpdate()
	}
	err = s.Data.Update(func() error {
		if err := s.admit(name); err != nil {
			return err
		}
		if err := s.precondition(name, ifMatch, ifNoneMatch); err != nil {
			return err
		}
		return s.Data.Root().Rename(tmp, name)
	})
	if err != nil {
		_ = s.Data.Root().Remove(tmp)
		if errors.Is(err, errPrecondition) {
			if ifNoneMatch {
				writeError(w, http.StatusPreconditionFailed, "something already exists at this path")
			} else {
				writeError(w, http.StatusPreconditionFailed, "the file changed or is gone")
			}
			return
		}
		fileError(w, err)
		return
	}
	// A directory moved or removed since then has nothing left to sync.
	if err := s.Data.SyncDir(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fileError(w, fmt.Errorf("syncing the directory: %w", err))
		return
	}
	if tag != "" {
		w.Header().Set("ETag", `"`+tag+`"`)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request) {
	name, err := cleanFilePath(r.PathValue("path"))
	if err != nil || name == "." {
		writeError(w, http.StatusBadRequest, "refusing to delete the data directory")
		return
	}
	err = s.Data.Update(func() error {
		if err := s.admit(name); err != nil {
			return err
		}
		if _, err := s.Data.Root().Lstat(name); err != nil {
			return err
		}
		if r.URL.Query().Get("recursive") == "true" {
			return s.Data.Root().RemoveAll(name)
		}
		return s.Data.Root().Remove(name)
	})
	if err != nil {
		fileError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// postFile runs an operation on a path: ?op=mkdir or ?op=rename&to=<path>.
func (s *Server) postFile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	op := q.Get("op")
	if op != "mkdir" && op != "rename" {
		writeError(w, http.StatusBadRequest, "op must be mkdir or rename")
		return
	}
	name, err := cleanFilePath(r.PathValue("path"))
	if err != nil || name == "." {
		writeError(w, http.StatusBadRequest, "a path is required")
		return
	}
	if op == "mkdir" {
		s.mkdir(w, name)
		return
	}
	to, err := cleanFilePath(q.Get("to"))
	if err != nil || to == "." {
		writeError(w, http.StatusBadRequest, "to must name a path")
		return
	}
	s.rename(w, name, to)
}

// admit is called within Update, before a change of the files at names. An open
// question about the world ends with it: its answer was for the files before.
func (s *Server) admit(names ...string) error {
	for _, name := range names {
		if err := s.Data.Admit(name); err != nil {
			return err
		}
	}
	return s.Data.Edited()
}

func (s *Server) mkdir(w http.ResponseWriter, name string) {
	err := s.Data.Update(func() error {
		if err := s.admit(name); err != nil {
			return err
		}
		if _, err := s.Data.Root().Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			if err == nil {
				return syscall.EEXIST
			}
			return err
		}
		return s.Data.Root().MkdirAll(name, 0o755)
	})
	if err != nil {
		fileError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// rename moves name to to, creating to's parents, and never replaces
// anything at to. A symbolic link is renamed, not what it points to.
func (s *Server) rename(w http.ResponseWriter, name, to string) {
	err := s.Data.Update(func() error {
		if err := s.admit(name, to); err != nil {
			return err
		}
		if strings.HasPrefix(to, name+"/") {
			return syscall.EINVAL
		}
		if _, err := s.Data.Root().Lstat(name); err != nil {
			return err
		}
		if _, err := s.Data.Root().Lstat(to); !errors.Is(err, fs.ErrNotExist) {
			if err == nil {
				return syscall.EEXIST
			}
			return err
		}
		if dir := path.Dir(to); dir != "." {
			if err := s.Data.Root().MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		return s.Data.Root().Rename(name, to)
	})
	if err != nil {
		fileError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// managed returns the FileInfo.Managed mark of each path the runtime
// manages. A state file that can't be read costs its marks, not the
// listing.
func (s *Server) managed() map[string]string {
	out := map[string]string{}
	if paths, err := modpack.IndexPaths(s.Data); err == nil {
		for _, p := range paths {
			out[p] = agentv1.ManagedModpack
		}
	} else {
		s.log().Warn("listing without modpack marks", "err", err)
	}
	if paths, err := addons.InstalledPaths(s.Data); err == nil {
		for _, p := range paths {
			out[p] = agentv1.ManagedAddon
		}
	} else {
		s.log().Warn("listing without addon marks", "err", err)
	}
	return out
}
