package addons

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
)

func (s *Syncer) cachePath(sum fetch.Checksum) string {
	return filepath.Join(cacheDir, sum.FileName())
}

func (s *Syncer) fetch(ctx context.Context, a runtimev1.Addon, sum fetch.Checksum) error {
	cached := s.cachePath(sum)
	if s.exists(cached) {
		if s.matches(cached, sum) {
			return nil
		}
		_ = s.Dir.Update(func() error { return s.Dir.Root().Remove(cached) })
	}
	var path string
	err := fetch.Retry(ctx, 3, func() error {
		f, name, err := s.Dir.CreateTemp(cacheDir, ".download-")
		if err != nil {
			return err
		}
		if _, err := s.Downloader.FetchTo(ctx, a.URL, f, sum, maxAddonBytes); err != nil {
			_ = s.Dir.Root().Remove(name)
			return err
		}
		path = name
		return nil
	})
	if err != nil {
		if _, ok := errors.AsType[*fetch.MismatchError](err); ok {
			return &Error{Reason: agentv1.ReasonAddonChecksumMismatch, Addon: a.Name, Err: err}
		}
		return &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: a.Name, Err: err}
	}
	// The file API writes the cache too, so publishing into it takes the
	// volume's lock; the download does not, so those writes never wait on it.
	if err := s.Dir.Update(func() error { return s.Dir.Root().Rename(path, cached) }); err != nil {
		_ = s.Dir.Root().Remove(path)
		return &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: a.Name, Err: err}
	}
	s.log().Info("downloaded addon", "addon", a.Name, "url", fetch.Redact(a.URL))
	return nil
}

// install copies w's cached file into place. Files can change while addons
// download, so the destination is checked again right before: an absent
// one is created without replacing what appeared meanwhile, a recorded
// one is replaced only while unchanged.
func (s *Syncer) install(w want, in installed, owned bool) error {
	root := s.Dir.Root()
	failed := func(err error) error {
		return &Error{Reason: agentv1.ReasonAddonDownloadFailed, Addon: w.addon.Name, Err: fmt.Errorf("installing %s: %w", w.path, err)}
	}
	tmp, err := s.copyToTemp(s.cachePath(w.sum), w.path)
	if err != nil {
		return failed(err)
	}
	defer func() { _ = root.Remove(tmp) }()
	return s.Dir.Update(func() error {
		if owned && s.exists(w.path) {
			if !s.unchanged(in) {
				return conflict(w.addon.Name, "%s was changed since the runtime installed it; remove or rename it", w.path)
			}
			if err := root.Rename(tmp, w.path); err != nil {
				return failed(err)
			}
			return nil
		}
		err := root.Link(tmp, w.path)
		if err != nil && !errors.Is(err, fs.ErrExist) && !s.exists(w.path) {
			// A volume without hard links: the lock still keeps
			// file-manager writes out.
			err = root.Rename(tmp, w.path)
		}
		switch {
		case err == nil, s.matches(w.path, w.sum):
			return nil
		case s.exists(w.path):
			return conflict(w.addon.Name, "%s appeared while the addon downloaded and was not installed by the runtime; remove or rename it", w.path)
		}
		return failed(err)
	})
}

func (s *Syncer) exists(name string) bool {
	_, err := s.Dir.Root().Lstat(name)
	return err == nil
}

func (s *Syncer) verify(name string, sum fetch.Checksum) (bool, error) {
	f, _, err := datadir.OpenRegular(s.Dir.Root(), name)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sum.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return sum.Matches(h.Sum(nil)), nil
}

func (s *Syncer) matches(name string, sum fetch.Checksum) bool {
	ok, err := s.verify(name, sum)
	return err == nil && ok
}

func (s *Syncer) unchanged(in installed) bool {
	sum, err := fetch.ParseChecksum(in.Checksum)
	return err == nil && s.matches(in.Path, sum)
}

// The caller holds the volume lock.
func (s *Syncer) removeIfUnchanged(in installed, replacement string) error {
	old, err := s.Dir.Root().Lstat(in.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	// A case-only rename can still point to the file we just verified.
	if replacement != "" {
		current, err := s.Dir.Root().Lstat(replacement)
		if err != nil {
			return err
		}
		if os.SameFile(old, current) {
			return nil
		}
	}
	// A file that cannot be read now was not changed by hand.
	same := false
	if sum, err := fetch.ParseChecksum(in.Checksum); err == nil {
		same, err = s.verify(in.Path, sum)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		}
	}
	if !same {
		s.log().Info("keeping removed addon's file, it was changed by hand", "addon", in.Name, "path", in.Path)
		return nil
	}
	if err := s.Dir.Root().Remove(in.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s.log().Info("uninstalled addon", "addon", in.Name, "path", in.Path)
	return nil
}

// pruneCache removes cached files no listed addon uses, and stale
// temporary downloads. Behind a symbolic link it could be the world.
func (s *Syncer) pruneCache(keep map[string]bool) {
	_ = s.Dir.Update(func() error {
		for dir := cacheDir; dir != "."; dir = filepath.Dir(dir) {
			fi, err := s.Dir.Root().Lstat(dir)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil || !fi.IsDir() {
				s.log().Warn("not cleaning the addon cache: expected a directory without symbolic links", "path", dir)
				return nil
			}
		}
		entries, err := fs.ReadDir(s.Dir.Root().FS(), cacheDir)
		if err != nil {
			return nil
		}
		for _, e := range entries {
			if !keep[e.Name()] {
				_ = s.Dir.Root().RemoveAll(filepath.Join(cacheDir, e.Name()))
			}
		}
		return nil
	})
}

// copyToTemp copies src to a new temporary file next to dst, both relative
// to the data directory, and returns its name.
func (s *Syncer) copyToTemp(src, dst string) (string, error) {
	in, _, err := datadir.OpenRegular(s.Dir.Root(), src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, name, err := s.Dir.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(0o644)
	}
	// The journal must not outlive the content it records.
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = s.Dir.Root().Remove(name)
		return "", err
	}
	return name, nil
}
