package modpack

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
)

type override struct {
	rel string
	f   *zip.File
}

// entryReader keeps the error of reading a ZIP entry apart from one of
// writing its content to the volume.
type entryReader struct {
	io.Reader
	err error
}

func (r *entryReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if err != io.EOF {
		r.err = err
	}
	return n, err
}

// extract writes an override into a temporary file next to its
// destination, failing once it would write more than limit bytes, and
// returns its name, SHA-256 and size.
func (s *Syncer) extract(o override, limit int64, buf []byte) (string, []byte, int64, error) {
	invalid := func(err error) error { return &Error{Reason: agentv1.ReasonModpackInvalid, Path: o.rel, Err: err} }
	rc, err := o.f.Open()
	if err != nil {
		return "", nil, 0, invalid(err)
	}
	defer rc.Close()
	if err := s.checkDir(path.Dir(o.rel)); err != nil {
		return "", nil, 0, err
	}
	out, name, err := s.Dir.CreateTemp(path.Dir(o.rel), ".modpack-")
	if err != nil {
		return "", nil, 0, fmt.Errorf("installing %s: %w", o.rel, err)
	}
	h := sha256.New()
	entry := &entryReader{Reader: rc}
	n, err := io.CopyBuffer(io.MultiWriter(out, h), io.LimitReader(entry, limit+1), buf)
	if err == nil {
		err = out.Chmod(0o644)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	switch {
	case err == nil && n > limit:
		err = invalid(errors.New("the overrides are larger than the pack declares"))
	case entry.err != nil:
		err = invalid(entry.err)
	}
	if err != nil {
		_ = s.Dir.Root().Remove(name)
		return "", nil, n, err
	}
	return name, h.Sum(nil), n, nil
}

// stagedOverride is an override's content in a temporary file next to its
// destination.
type stagedOverride struct {
	rel, tmp string
	sum      []byte
}

// stageOverrides extracts every override, at most limit bytes in total. The
// caller removes what it returns, also after an error.
func (s *Syncer) stageOverrides(ctx context.Context, overrides []override, limit int64) ([]stagedOverride, error) {
	staged := make([]stagedOverride, 0, len(overrides))
	buf := make([]byte, 32<<10)
	for _, o := range overrides {
		if err := ctx.Err(); err != nil {
			return staged, err
		}
		tmp, sum, n, err := s.extract(o, limit, buf)
		if err != nil {
			return staged, err
		}
		staged = append(staged, stagedOverride{o.rel, tmp, sum})
		limit -= n
	}
	if len(staged) == 0 {
		return nil, nil
	}
	// The journal must not outlive the content it records. A pack can hold
	// thousands of small overrides: one sync is far cheaper than one each.
	return staged, datadir.SyncFS(s.Dir.Path)
}

func (s *Syncer) placeOverrides(ctx context.Context, st *state, staged []stagedOverride, saveDir string) error {
	buf := make([]byte, 32<<10)
	for _, o := range staged {
		if err := ctx.Err(); err != nil {
			return err
		}
		var changed bool
		err := s.Dir.Update(func() error {
			var err error
			changed, err = s.placeOverride(st, o, saveDir, buf)
			return err
		})
		if err != nil {
			return err
		}
		// Checkpoint each change before touching the next file. A pack
		// update can include thousands of already installed overrides.
		if changed {
			if err := s.checkpoint(st); err != nil {
				return err
			}
		}
	}
	return nil
}

// placeOverride moves a staged override into place and reports whether st
// changed. The caller holds the volume's lock.
func (s *Syncer) placeOverride(st *state, o stagedOverride, saveDir string, buf []byte) (bool, error) {
	rel, tmp, sum := o.rel, o.tmp, o.sum
	if err := s.checkDir(path.Dir(rel)); err != nil {
		return false, err
	}
	root := s.Dir.Root()
	sha := hex.EncodeToString(sum)
	recordNew := func() (bool, error) {
		fi, err := root.Lstat(rel)
		if err != nil {
			return false, err
		}
		return st.recordOverride(overrideRec{Path: rel, SHA256: sha, Size: fi.Size(), MTime: fi.ModTime()}), nil
	}
	fi, err := root.Lstat(rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := root.Link(tmp, rel); err != nil && !exists(root, rel) {
			if err := root.Rename(tmp, rel); err != nil {
				return false, fmt.Errorf("installing %s: %w", rel, err)
			}
		}
		s.log().Info("installed modpack override", "path", rel)
		return recordNew()
	case err != nil:
		return false, &Error{Reason: agentv1.ReasonModpackConflict, Path: rel, Err: err}
	case !fi.Mode().IsRegular():
		return false, modpackError(agentv1.ReasonModpackConflict, rel, "is not a regular file; remove it or add an exclude")
	}
	newSum := fetch.Checksum{Algorithm: "sha256", Sum: sum}
	if same, err := verifyWithBuffer(root, rel, newSum, buf); err != nil {
		return false, err
	} else if same {
		return recordNew()
	}
	if i := slices.IndexFunc(st.Overrides, func(o overrideRec) bool { return o.Path == rel }); i >= 0 {
		if !s.overrideUnchanged(st.Overrides[i], buf) {
			// Editing configuration is the norm: the user's file stays.
			s.log().Info("keeping a modpack override changed by hand", "path", rel)
			changed := !st.Overrides[i].Kept
			st.Overrides[i].Kept = true
			return changed, nil
		}
		if err := root.Rename(tmp, rel); err != nil {
			return false, err
		}
		s.log().Info("updated modpack override", "path", rel)
		return recordNew()
	}
	if i := slices.IndexFunc(st.Files, func(f fileRec) bool { return f.Path == rel }); i >= 0 {
		if !s.fileUnchanged(st.Files[i]) {
			return false, changedByHand(rel)
		}
		if err := root.Rename(tmp, rel); err != nil {
			return false, err
		}
		return recordNew()
	}
	// Not the runtime's, such as a configuration a mod wrote on an
	// earlier start: replaced, after a copy is put aside.
	saved, err := s.savePath(saveDir, rel, buf)
	if err != nil {
		return false, fmt.Errorf("saving %s: %w", rel, err)
	}
	if err := s.checkDir(path.Dir(saved)); err != nil {
		return false, err
	}
	if err := root.MkdirAll(path.Dir(saved), 0o755); err != nil {
		return false, err
	}
	if err := root.Rename(rel, saved); err != nil {
		return false, fmt.Errorf("saving %s: %w", rel, err)
	}
	if err := root.Rename(tmp, rel); err != nil {
		return false, fmt.Errorf("installing %s: %w", rel, err)
	}
	s.log().Info("replaced a file with a modpack override, keeping a copy", "path", rel, "savedAs", saved)
	st.Replaced = slices.DeleteFunc(st.Replaced, func(r replacedRec) bool { return r.Path == rel && r.SavedAs == saved })
	st.Replaced = append(st.Replaced, replacedRec{Path: rel, SavedAs: saved})
	return recordNew()
}

// savePath returns where to put rel aside: in saveDir, or a numbered folder
// next to it while that already holds other content for rel.
func (s *Syncer) savePath(saveDir, rel string, buf []byte) (string, error) {
	root := s.Dir.Root()
	saved := path.Join(saveDir, rel)
	if !exists(root, saved) {
		return saved, nil
	}
	f, _, err := datadir.OpenRegular(root, rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, struct{ io.Reader }{f}, buf); err != nil {
		return "", err
	}
	sum := fetch.Checksum{Algorithm: "sha256", Sum: h.Sum(nil)}
	for n := 2; exists(root, saved); n++ {
		if same, _ := verifyWithBuffer(root, saved, sum, buf); same {
			break
		}
		saved = path.Join(fmt.Sprintf("%s-%d", saveDir, n), rel)
	}
	return saved, nil
}

// overrideUnchanged reports whether rec's file still has the content the
// runtime installed. A kept one does not, unless edited back.
func (s *Syncer) overrideUnchanged(rec overrideRec, buf []byte) bool {
	sum, err := fetch.ParseChecksum("sha256:" + rec.SHA256)
	if err != nil {
		return false
	}
	same, err := verifyWithBuffer(s.Dir.Root(), rec.Path, sum, buf)
	return same && err == nil
}
