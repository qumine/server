package httpapi

import (
	"archive/zip"
	"compress/flate"
	"context"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"syscall"

	"github.com/qumine/server/datadir"
)

// storedExts are files compressed already: deflating them again costs CPU
// the game shares, for nothing.
var storedExts = map[string]bool{
	".jar": true, ".zip": true, ".gz": true, ".mca": true, ".mcr": true, ".png": true,
	".jpg": true, ".ogg": true, ".zst": true, ".xz": true,
}

// archive streams name, a directory or the regular file f, as a zip: one
// at a time per agent, never following symbolic links, without special
// files, the agent's upload temporaries, or .qumine at the root. Once the
// headers are sent, an error can only cut the stream.
func (s *Server) archive(w http.ResponseWriter, r *http.Request, name string, f *os.File, fi fs.FileInfo) {
	if !s.archiving.CompareAndSwap(false, true) {
		writeError(w, http.StatusConflict, "another folder download is running")
		return
	}
	defer s.archiving.Store(false)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	// A stream, also when small: no Content-Length.
	_ = http.NewResponseController(w).Flush()
	zw := zip.NewWriter(w)
	// ZIP closes each entry before opening the next, so one compressor
	// can serve the entire download, even with stored files in between.
	var compressor *flate.Writer
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		if compressor == nil {
			var err error
			compressor, err = flate.NewWriter(out, flate.BestSpeed)
			return compressor, err
		}
		compressor.Reset(out)
		return compressor, nil
	})
	var err error
	if fi.IsDir() {
		err = s.zipDir(r.Context(), zw, name)
	} else {
		err = zipFile(r.Context(), zw, path.Base(name), f, fi, nil)
	}
	if err == nil {
		err = zw.Close()
	}
	if err != nil {
		s.log().Warn("folder download cut", "path", name, "err", err)
	}
}

func (s *Server) zipDir(ctx context.Context, zw *zip.Writer, name string) error {
	buf := make([]byte, 32<<10)
	return fs.WalkDir(s.Data.Root().FS(), name, func(p string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if p == name {
			return err
		}
		if err != nil {
			// A directory that vanished or can't be read: what it held
			// is left out.
			s.log().Warn("folder download skips a directory", "path", p, "err", err)
			return nil
		}
		rel := p
		if name != "." {
			rel = strings.TrimPrefix(p, name+"/")
		}
		switch {
		case d.IsDir():
			if name == "." && rel == datadir.StateDir {
				return fs.SkipDir
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			h := &zip.FileHeader{Name: rel + "/", Modified: info.ModTime()}
			h.SetMode(info.Mode())
			_, err = zw.CreateHeader(h)
			return err
		case d.Type().IsRegular() && !isUploadTemp(d.Name()):
			// A file swapped for a FIFO since the listing would block the
			// open; the descriptor's type is checked in zipFile.
			f, err := s.Data.Root().OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				s.log().Warn("folder download skips a file", "path", p, "err", err)
				return nil
			}
			defer f.Close()
			fi, err := f.Stat()
			if err != nil || !fi.Mode().IsRegular() {
				return nil
			}
			return zipFile(ctx, zw, rel, f, fi, buf)
		}
		// Symbolic links and special files.
		return nil
	})
}

// Check each read, including when compression hasn't emitted output yet.
type zipSource struct {
	ctx  context.Context
	file *os.File
}

func (s zipSource) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	return s.file.Read(p)
}

func zipFile(ctx context.Context, zw *zip.Writer, name string, f *os.File, fi fs.FileInfo, buf []byte) error {
	h := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: fi.ModTime()}
	if storedExts[strings.ToLower(path.Ext(name))] {
		h.Method = zip.Store
	}
	h.SetMode(fi.Mode())
	ew, err := zw.CreateHeader(h)
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(ew, zipSource{ctx, f}, buf)
	return err
}

// isUploadTemp reports whether base is the temporary file of a PUT:
// "." + name + ".upload-" + 12 hex digits.
func isUploadTemp(base string) bool {
	prefix, suffix, ok := strings.CutLast(base, ".upload-")
	return ok && strings.HasPrefix(prefix, ".") && isLowerHex(suffix, 12)
}
