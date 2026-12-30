package dist

import (
	"archive/zip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
)

// Progress contains no URL, headers, file paths or user-provided names.
// Verified is one completed artifact, and Bytes is its verified size. Mirror is
// hit or miss for one a mirror or cache delivered, if it said so, and fallback
// for one that came from its site after a cache was asked.
type Progress struct {
	Phase, Cache, Source, Artifact, Mirror string
	Verified                               bool
	Bytes                                  int64
}

func (c *Client) report(p Progress) {
	if c.Observe != nil {
		c.Observe(p)
	}
}

// One active install per volume. The cache is excluded from world backups.
const runtimeCache = "cache/qumine-runtime"
const maxPackage = 512 << 20

// Installed reports whether some release was installed on the volume. Every
// start leaves its files there, and no backup has them.
func Installed(d *datadir.Dir) bool {
	return datadir.Exists(filepath.Join(d.Path, runtimeCache)) || datadir.Exists(filepath.Join(d.Path, inputsDir))
}

// Copy before verifying. A server or file manager can change the volume;
// never execute or unpack bytes directly from it.
func copyVerified(ctx context.Context, d *datadir.Dir, cached, file, digest string, h hash.Hash, limit int64) (string, error) {
	src, err := d.Root().OpenFile(cached, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return "empty", nil
	}
	if err != nil {
		return "", err
	}
	defer src.Close()
	fi, err := src.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || fi.Size() > limit {
		return "mismatch", nil
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(src, limit+1))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if n > limit || hex.EncodeToString(h.Sum(nil)) != digest {
		return "mismatch", os.Remove(file)
	}
	return "verified", nil
}

func writeCache(d *datadir.Dir, name string, write func(io.Writer) error) error {
	f, tmp, err := d.CreateTemp(filepath.Dir(name), ".runtime-")
	if err != nil {
		return err
	}
	defer func() { _ = d.Root().Remove(tmp) }()
	err = write(f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return d.Root().Rename(tmp, name)
}

// Install restores a verified private copy or installs from the pinned
// sources. Never consult version APIs or run an installer on a cache hit.
func (c Client) Install(ctx context.Context, d *datadir.Dir, r Release, work string, log io.Writer) (*config.RuntimeInfo, error) {
	digest := r.InstallSHA256
	if r.Runtime() == "native" && digest == "" {
		digest = r.Digest
	}
	if !hex64.MatchString(digest) {
		return nil, fmt.Errorf("missing installation digest for %s %s", r.Software, r.Version)
	}
	if err := os.Mkdir(work, 0700); err != nil {
		return nil, err
	}
	if r.Software == Pumpkin && r.InstallSHA256 != "" {
		if err := c.lockedPumpkin(ctx, d, &r, work); err != nil {
			return nil, err
		}
		digest = r.Digest
	}
	pack := filepath.Join(work, ".package")
	c.report(Progress{Phase: "CheckingCache"})
	cache, err := copyVerified(ctx, d, runtimeCache, pack, digest, sha256.New(), maxPackage)
	if err != nil {
		return nil, err
	}
	c.report(Progress{Phase: "CheckingCache", Cache: cache})
	switch {
	case cache == "verified":
		c.report(Progress{Phase: "Installing", Source: "cache"})
		fmt.Fprintf(log, "verified cached %s %s\n", r.Software, r.Version)
	case r.Runtime() == "native":
		if r.Software == Bedrock {
			c.UserAgent = "Minecraft Server"
		}
		fmt.Fprintf(log, "downloading %s %s\n", r.Software, r.Version)
		if err := c.fetchVerified(ctx, r.URL, "sha256", digest, pack, maxPackage); err != nil {
			return nil, err
		}
		c.report(Progress{Phase: "Installing"})
		if err := cacheFile(d, runtimeCache, pack); err != nil {
			return nil, err
		}
	default:
		return c.reinstall(ctx, d, r, work, digest, log)
	}
	return unpackRuntime(work, pack, r)
}

// reinstall rebuilds a locked Java installation the cache lacks. A portable
// lock contains no URLs, so it resolves the same concrete selector and
// authenticates the whole prepared installation.
func (c *Client) reinstall(ctx context.Context, d *datadir.Dir, r Release, work, digest string, log io.Writer) (*config.RuntimeInfo, error) {
	if r.URL == "" {
		upstream, err := c.Resolve(ctx, r.Software, r.Version, r.Selection())
		if err != nil {
			return nil, err
		}
		if upstream.Runtime() != r.Runtime() || upstream.LoaderVersion != r.LoaderVersion || upstream.Build != r.Build {
			return nil, errors.New("upstream artifact differs from the selected runtime")
		}
		r.Artifact = *upstream
	}
	var result *config.RuntimeInfo
	err := writeCache(d, runtimeCache, func(w io.Writer) error {
		ri, got, err := c.InstallJava(ctx, &r.Artifact, work, w, log)
		if err != nil {
			return err
		}
		if got != digest {
			return fmt.Errorf("%s %s installation SHA-256 mismatch: got %s, expected %s", r.Software, r.Version, got, digest)
		}
		if err := r.CheckInfo(ri); err != nil {
			return err
		}
		result = ri
		return nil
	})
	return result, err
}

// unpackRuntime puts the verified package's launch files into work.
func unpackRuntime(work, pack string, r Release) (*config.RuntimeInfo, error) {
	if r.Software == Pumpkin {
		if err := os.Chmod(pack, 0755); err != nil {
			return nil, err
		}
		if err := os.Rename(pack, filepath.Join(work, "pumpkin")); err != nil {
			return nil, err
		}
		return r.RuntimeInfo(), nil
	}
	if err := unpack(work, pack); err != nil {
		return nil, err
	}
	if r.Software == Bedrock {
		if err := os.Chmod(filepath.Join(work, "bedrock_server"), 0755); err != nil {
			return nil, err
		}
		return r.RuntimeInfo(), nil
	}
	ri, err := config.LoadRuntimeInfo(filepath.Join(work, "runtime.json"))
	if err != nil {
		return nil, err
	}
	return ri, r.CheckInfo(ri)
}

func unpack(dir, pack string) error {
	defer os.Remove(pack)
	z, err := zip.OpenReader(pack)
	if err != nil {
		return err
	}
	defer z.Close()
	return os.CopyFS(dir, &z.Reader)
}

// A bare deployment can use an upstream version before it has a trusted
// installation digest. In that case only cache original inputs. Resolve
// their checksums outside /data on every boot and rebuild private launch
// files. Never launch a package authenticated by a writable sidecar.
const inputsDir = "cache/qumine-inputs"

type sourceCache struct {
	dir      *datadir.Dir
	seen     map[string]bool
	hits     int
	mismatch bool
}

// newDigest returns the hash that checks a lowercase hex digest, or nil if
// the algorithm is unknown or the digest is malformed.
func newDigest(algorithm, digest string) hash.Hash {
	switch {
	case algorithm == "sha1" && hex40.MatchString(digest):
		return sha1.New()
	case algorithm == "sha256" && hex64.MatchString(digest):
		return sha256.New()
	}
	return nil
}

func (s *sourceCache) restore(ctx context.Context, algorithm, digest, dst string, limit int64) (bool, error) {
	h := newDigest(algorithm, digest)
	if h == nil {
		return false, errors.New("invalid upstream checksum")
	}
	name := algorithm + "-" + digest
	s.seen[name] = true
	result, err := copyVerified(ctx, s.dir, inputsDir+"/"+name, dst, digest, h, limit)
	if result == "verified" {
		s.hits++
	}
	if result == "mismatch" {
		s.mismatch = true
	}
	return result == "verified", err
}

func (s *sourceCache) save(algorithm, digest, src string) error {
	return cacheFile(s.dir, inputsDir+"/"+algorithm+"-"+digest, src)
}

func cacheFile(d *datadir.Dir, name, src string) error {
	return writeCache(d, name, func(dst io.Writer) error {
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(dst, f)
		return err
	})
}

func (s *sourceCache) prune() {
	files, _ := fs.ReadDir(s.dir.Root().FS(), inputsDir)
	for _, file := range files {
		name := file.Name()
		alg, digest, _ := strings.Cut(name, "-")
		if file.Type().IsRegular() && !s.seen[name] && newDigest(alg, digest) != nil {
			_ = s.dir.Root().Remove(inputsDir + "/" + name)
		}
	}
}

// InstallUpstream is the standalone path for a Java release without an
// installation lock. An operator that checked the installation uses Install.
func (c Client) InstallUpstream(ctx context.Context, d *datadir.Dir, a Artifact, work string, log io.Writer) (*config.RuntimeInfo, error) {
	c.sources = &sourceCache{dir: d, seen: map[string]bool{}}
	c.report(Progress{Phase: "CheckingCache"})
	ri, err := c.prepareJava(ctx, &a, work, log)
	if err != nil {
		return nil, err
	}
	sources := c.sources
	p := Progress{Phase: "Installing", Cache: "empty"}
	switch {
	case sources.mismatch:
		p.Cache = "mismatch"
	case sources.hits == len(sources.seen):
		p.Cache, p.Source = "verified", "cache"
	case sources.hits > 0:
		p.Cache = "partial"
	}
	c.report(p)
	sources.prune()
	return ri, nil
}
