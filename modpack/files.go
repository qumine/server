package modpack

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"sync"
	"syscall"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/fetch"
	"github.com/qumine/server/modpack/mrpack"
)

// forDownloads calls fn once for each distinct content, even one needed at
// several paths.
func forDownloads(ctx context.Context, need []pending, fn func(pending) error) error {
	var distinct []pending
	seen := map[string]bool{}
	for _, in := range need {
		if !seen[in.f.SHA512] {
			seen[in.f.SHA512] = true
			distinct = append(distinct, in)
		}
	}
	if err := fetch.Each(ctx, distinct, fn); err != nil {
		return err
	}
	return ctx.Err()
}

// checkDownloads checks that one of each file's sources serves it, so an
// upgrade Job does not download the whole pack twice. A normal startup skips
// it and only fetches missing content.
func (s *Syncer) checkDownloads(ctx context.Context, need []pending) error {
	return forDownloads(ctx, need, func(in pending) error {
		var errs []error
		for _, u := range in.f.Downloads {
			err := s.Downloader.Available(ctx, u, in.f.Size, slackSize(in.f.Size))
			if err == nil {
				return nil
			}
			errs = append(errs, err)
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		return &Error{Reason: agentv1.ReasonModpackDownloadFailed, Path: in.f.Path, Err: fmt.Errorf("required file unavailable: %w", errors.Join(errs...))}
	})
}

func (s *Syncer) cachePath(sum fetch.Checksum) string { return path.Join(cacheDir, sum.FileName()) }

func downloadError(err error, p string) error {
	// A checksum mismatch takes precedence across all attempted URLs.
	reason := agentv1.ReasonModpackDownloadFailed
	if _, ok := errors.AsType[*fetch.MismatchError](err); ok {
		reason = agentv1.ReasonModpackChecksumMismatch
	} else if errors.Is(err, fetch.ErrTooLarge) {
		reason = agentv1.ReasonModpackInvalid
	}
	return &Error{Reason: reason, Path: p, Err: err}
}

// stageFile verifies the cache before reading a bundled JAR or trying mirrors.
func (s *Syncer) stageFile(ctx context.Context, plan *Plan, p string, urls []string, sum fetch.Checksum, size int64) error {
	cached := s.cachePath(sum)
	root := s.Dir.Root()
	if err := s.checkDir(cacheDir); err != nil {
		return err
	}
	if ok, _ := verify(root, cached, sum); ok {
		return nil
	}
	_ = s.Dir.Update(func() error { return root.Remove(cached) })
	if zf := plan.embedded[p]; zf != nil {
		return s.stageJar(ctx, zf, sum)
	}
	var errs []error
	for _, u := range urls {
		name, err := s.download(ctx, u, sum, size)
		if err == nil {
			// Installed files are hard links of the cache.
			err = root.Chmod(name, 0o644)
			if err == nil {
				err = s.Dir.Update(func() error { return root.Rename(name, cached) })
			}
			if err != nil {
				_ = root.Remove(name)
				return err
			}
			s.log().Info("downloaded modpack file", "path", p, "url", fetch.Redact(u))
			return nil
		}
		errs = append(errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	err := errors.Join(errs...)
	if err == nil {
		err = errors.New("no download URL")
	}
	return downloadError(err, p)
}

// slackSize is the most a file may have whose index gives it size bytes.
func slackSize(size int64) int64 { return min(size+mrpack.SizeSlack, mrpack.MaxFileBytes) }

// download fetches a file of at most limit bytes with the checksum into the
// cache's folder, and returns its temporary name there.
func (s *Syncer) download(ctx context.Context, u string, sum fetch.Checksum, limit int64) (string, error) {
	var name string
	err := fetch.Retry(ctx, 3, func() error {
		f, n, err := s.Dir.CreateTemp(cacheDir, ".download-")
		if err != nil {
			return err
		}
		if _, err := s.Downloader.FetchTo(ctx, u, f, sum, limit); err != nil {
			_ = s.Dir.Root().Remove(n)
			return err
		}
		name = n
		return nil
	})
	return name, err
}

// stage puts the content of the files into the cache, and returns why for each
// that it couldn't, by SHA-512. Those larger than the index says come last,
// once it's known what the others took of the volume's space.
func (s *Syncer) stage(ctx context.Context, p *Plan, need []pending) map[string]error {
	var mu sync.Mutex
	failed := map[string]error{}
	var larger []pending
	try := func(in pending, limit int64) error {
		cached := exists(s.Dir.Root(), s.cachePath(in.sum))
		err := s.stageFile(ctx, p, in.f.Path, in.f.Downloads, in.sum, limit)
		if err == nil && !cached {
			// checkSpace counted the size that the index gives.
			if fi, err := s.Dir.Root().Lstat(s.cachePath(in.sum)); err == nil {
				mu.Lock()
				p.spare += in.f.Size - fi.Size()
				mu.Unlock()
			}
		}
		return err
	}
	_ = forDownloads(ctx, need, func(in pending) error {
		err := try(in, in.f.Size)
		mu.Lock()
		defer mu.Unlock()
		if errors.Is(err, fetch.ErrTooLarge) && in.f.Size < slackSize(in.f.Size) {
			larger = append(larger, in)
		} else if err != nil {
			failed[in.f.SHA512] = err
		}
		return nil
	})
	for _, in := range larger {
		if err := try(in, min(slackSize(in.f.Size), in.f.Size+max(0, p.spare))); err != nil {
			failed[in.f.SHA512] = err
		}
	}
	return failed
}

// install puts the cached content at p and returns what it installed.
// The destination is checked again under the volume's lock: an absent
// one is created without replacing what appeared meanwhile, the
// runtime's own one replaced only while unchanged (nil: p was absent).
func (s *Syncer) install(p string, sum fetch.Checksum, unchanged func() bool) (fs.FileInfo, error) {
	root := s.Dir.Root()
	if err := s.checkDir(path.Dir(p)); err != nil {
		return nil, err
	}
	tmp, err := s.tempOf(s.cachePath(sum), p)
	if err != nil {
		return nil, fmt.Errorf("installing %s: %w", p, err)
	}
	defer func() { _ = root.Remove(tmp) }()
	var fi fs.FileInfo
	err = s.Dir.Update(func() error {
		if err := s.checkDir(path.Dir(p)); err != nil {
			return err
		}
		if err := s.place(tmp, p, sum, unchanged); err != nil {
			return err
		}
		var err error
		fi, err = root.Lstat(p)
		return err
	})
	return fi, err
}

// place moves tmp, whose content has the checksum, to p. The caller holds
// the volume's lock.
func (s *Syncer) place(tmp, p string, sum fetch.Checksum, unchanged func() bool) error {
	root := s.Dir.Root()
	if unchanged != nil && exists(root, p) {
		if !unchanged() {
			return changedByHand(p)
		}
		return root.Rename(tmp, p)
	}
	err := root.Link(tmp, p)
	if err != nil && !errors.Is(err, fs.ErrExist) && !exists(root, p) {
		// A volume without hard links: the lock still keeps
		// file-manager writes out.
		err = root.Rename(tmp, p)
	}
	if err == nil {
		return nil
	}
	if same, _ := verify(root, p, sum); same {
		return nil
	}
	if exists(root, p) {
		return modpackError(agentv1.ReasonModpackConflict, p, "appeared while the modpack was installed and was not installed by the runtime; remove it or add an exclude")
	}
	return fmt.Errorf("installing %s: %w", p, err)
}

// tempPrefix starts the name of a file staged next to its destination.
const tempPrefix = ".modpack-"

// tempName matches exactly what datadir.CreateTemp makes of tempPrefix.
var tempName = regexp.MustCompile(`^\.modpack-[A-Z2-7]{26}$`)

// removeLeftovers removes the files a killed install staged, from the
// folders it recorded and, as earlier versions recorded none, from those of
// the installed and the planned pack.
func (s *Syncer) removeLeftovers(st *state, p *Plan) error {
	dirs := slices.Concat(st.Staging,
		paths(st.Files, func(f fileRec) string { return path.Dir(f.Path) }),
		paths(st.Overrides, func(o overrideRec) string { return path.Dir(o.Path) }))
	if p != nil {
		dirs = append(dirs, p.dirs()...)
	}
	slices.Sort(dirs)
	root := s.Dir.Root()
	for _, dir := range slices.Compact(dirs) {
		_ = s.Dir.Update(func() error {
			if err := s.checkDir(dir); err != nil {
				return err
			}
			entries, err := fs.ReadDir(root.FS(), dir)
			for _, e := range entries {
				if e.Type().IsRegular() && tempName.MatchString(e.Name()) {
					_ = root.Remove(path.Join(dir, e.Name()))
				}
			}
			return err
		})
	}
	if len(st.Staging) == 0 {
		return nil
	}
	st.Staging = nil
	return s.checkpoint(st)
}

func exists(root *os.Root, p string) bool {
	_, err := root.Lstat(p)
	return err == nil
}

// tempOf makes a new temporary file next to dst with src's content, a
// hard link where the volume has them, and returns its name. Both are
// relative to the data directory.
func (s *Syncer) tempOf(src, dst string) (string, error) {
	root := s.Dir.Root()
	f, name, err := s.Dir.CreateTemp(path.Dir(dst), tempPrefix)
	if err != nil {
		return "", err
	}
	f.Close()
	if err := root.Remove(name); err != nil {
		return "", err
	}
	if root.Link(src, name) == nil {
		return name, nil
	}
	in, err := root.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = root.Remove(name)
		return "", err
	}
	return name, nil
}

// fileUnchanged reports whether rec's file still has the content the
// runtime installed: the same size and time, or else the same hash.
func (s *Syncer) fileUnchanged(rec fileRec) bool {
	fi, err := s.Dir.Root().Lstat(rec.Path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if fi.Size() == rec.Size && fi.ModTime().Equal(rec.MTime) {
		return true
	}
	same, err := verify(s.Dir.Root(), rec.Path, sha512Sum(rec.SHA512))
	return same && err == nil
}

// pruneCache removes cached files the pack does not use, and stale
// temporary downloads.
func (s *Syncer) pruneCache(keep map[string]bool) {
	_ = s.Dir.Update(func() error {
		if err := s.checkDir(cacheDir); err != nil {
			return err
		}
		entries, err := fs.ReadDir(s.Dir.Root().FS(), cacheDir)
		if err != nil {
			return nil
		}
		for _, e := range entries {
			if !keep[e.Name()] {
				_ = s.Dir.Root().RemoveAll(path.Join(cacheDir, e.Name()))
			}
		}
		return nil
	})
}

func sha512Sum(hexSum string) fetch.Checksum {
	sum, _ := hex.DecodeString(hexSum)
	return fetch.Checksum{Algorithm: "sha512", Sum: sum}
}

// verify reports whether the regular file p, relative to root, has the
// checksum. The open does not block, so a FIFO is refused instead of
// waiting for a writer. Tests count its calls.
var verify = func(root *os.Root, p string, sum fetch.Checksum) (bool, error) {
	return verifyWithBuffer(root, p, sum, nil)
}

func verifyWithBuffer(root *os.Root, p string, sum fetch.Checksum, buf []byte) (bool, error) {
	f, err := root.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return false, err
	}
	h := sum.New()
	if _, err := io.CopyBuffer(h, struct{ io.Reader }{f}, buf); err != nil {
		return false, err
	}
	return sum.Matches(h.Sum(nil)), nil
}
