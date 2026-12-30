package dist

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/qumine/server/fetch"
)

// artifactFile records the downloaded artifact for Prepare.
const artifactFile = "artifact.json"

// installerJar is the Forge or NeoForge installer's file name in the
// download directory.
const installerJar = "installer.jar"

// libraryDir is where loader libraries go, under the download directory.
const libraryDir = "loader/libraries"

const maxLibrarySize = 64 << 20

// Download verifies the inputs for a Java installation and records the
// artifact for Prepare. Native binaries are only needed at server startup.
func (c *Client) Download(ctx context.Context, a *Artifact, dir string, out io.Writer) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	name := "server.jar"
	if a.Software == NeoForge || a.Software == Forge {
		name = installerJar
	}
	if a.Runtime() == "native" {
		return fmt.Errorf("the native agent installs %s after EULA acceptance", a.Software)
	}
	fmt.Fprintf(out, "downloading %s %s from %s\n", a.Software, a.Version, a.URL)
	if err := c.fetchVerified(ctx, a.URL, a.Algorithm, a.Digest, filepath.Join(dir, name), 1<<30); err != nil {
		return err
	}
	fmt.Fprintf(out, "verified %s %s\n", a.Algorithm, a.Digest)
	if a.GameURL != "" {
		var dest string
		switch {
		case a.classicForge():
			dest = filepath.Join(dir, "loader", "minecraft_server."+a.Version+".jar")
		case a.Software == Forge || a.Software == NeoForge:
			jar := "server-" + a.Version + ".jar"
			if a.Software == Forge {
				jar = "server-" + a.Version + "-bundled.jar"
			}
			dest = filepath.Join(dir, libraryDir, "net/minecraft/server", a.Version, jar)
		default:
			dest = filepath.Join(dir, "bundle", "cache", "mojang_"+a.Version+".jar")
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		if err := c.fetchVerified(ctx, a.GameURL, "sha1", a.GameSHA1, dest, 1<<30); err != nil {
			return err
		}
	}
	if err := c.downloadLogging(ctx, a.Version, dir); err != nil {
		return err
	}
	if wantsFMLLibraries(a.Software, a.Version) {
		if err := c.downloadFMLNames(ctx, dir); err != nil {
			return err
		}
	}
	if _, m, err := a.modernForge(); err != nil {
		return err
	} else if m != nil {
		if err := c.fetchVerified(ctx, m.url(), "sha256", m.sha256, filepath.Join(dir, "loader", lwjgl3ifyJar), maxLwjgl3ifySize); err != nil {
			return err
		}
	}
	for _, l := range a.Libraries {
		if !fs.ValidPath(l.Path) {
			return fmt.Errorf("unsafe library path %q", l.Path)
		}
		dst := filepath.Join(dir, filepath.FromSlash(libraryDir), filepath.FromSlash(l.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := c.fetchVerified(ctx, l.URL, l.Algorithm, l.Digest, dst, maxLibrarySize); err != nil {
			return fmt.Errorf("library %s: %w", l.Name, err)
		}
		fmt.Fprintf(out, "verified %s (%s)\n", l.Name, l.Algorithm)
	}
	data, _ := json.MarshalIndent(a, "", "  ")
	return os.WriteFile(filepath.Join(dir, artifactFile), data, 0o644)
}

// fetchVerified puts url's content into dst, at most limit bytes, and keeps
// it only if its digest matches.
func (c *Client) fetchVerified(ctx context.Context, url, algorithm, digest, dst string, limit int64) error {
	source := "direct"
	if c.DownloadProxy != "" {
		source = "mirror"
	}
	id := algorithm + ":" + digest
	if c.sources != nil {
		hit, err := c.sources.restore(ctx, algorithm, digest, dst, limit)
		if err != nil {
			return err
		}
		if hit {
			return nil
		}
	}
	if c.DownloadProxy == "" && c.Cache != nil {
		done, err := c.fromCache(ctx, url, algorithm, digest, dst, limit)
		if done || err != nil {
			return err
		}
	}
	c.report(Progress{Phase: "Downloading", Source: source, Artifact: id})
	err := c.retry(ctx, func(ctx context.Context) error { return c.download(ctx, url, algorithm, digest, dst, limit) })
	if err != nil {
		return fmt.Errorf("%s download of %s: %w", source, id, err)
	}
	return nil
}

// fromCache makes the one attempt to get the file from the cache, and reports
// whether it did. Otherwise the file is to be downloaded from its own site,
// unless there is an error.
func (c *Client) fromCache(ctx context.Context, url, algorithm, digest, dst string, limit int64) (bool, error) {
	id := algorithm + ":" + digest
	h := newDigest(algorithm, digest)
	if h == nil {
		return false, nil // the download says so
	}
	c.report(Progress{Phase: "Downloading", Source: "mirror", Artifact: id})
	var hit bool
	err := c.keep(dst, algorithm, digest, func(w io.Writer) (n int64, err error) {
		n, hit, err = c.Cache.Get(ctx, fetch.CachedFile{URL: url, Digest: id, Hash: h, MaxBytes: limit}, w)
		return n, err
	}, func() string {
		if hit {
			return "hit"
		}
		return "miss"
	})
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fetch.ErrBlocked):
		return false, fmt.Errorf("download of %s: %w", id, err)
	case errors.Is(err, fetch.ErrNotCached):
		c.report(Progress{Phase: "Downloading", Mirror: "fallback"})
		return false, nil
	}
	return false, err
}

// keep has get write a checked file, puts it at dst and reports it. A failed
// one leaves nothing.
func (c *Client) keep(dst, algorithm, digest string, get func(io.Writer) (int64, error), mirror func() string) error {
	f, err := os.Create(dst + ".part")
	if err != nil {
		return err
	}
	defer os.Remove(dst + ".part")
	n, err := get(f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(dst+".part", dst); err != nil {
		return err
	}
	if c.sources != nil {
		if err := c.sources.save(algorithm, digest, dst); err != nil {
			return err
		}
	}
	c.report(Progress{Phase: "Downloading", Verified: true, Bytes: n, Mirror: mirror()})
	return nil
}

// download makes one attempt of fetchVerified. A failed one leaves no file.
func (c *Client) download(ctx context.Context, url, algorithm, digest, dst string, limit int64) error {
	if !strings.HasPrefix(url, "https://") {
		return fmt.Errorf("refusing non-https download %s", url)
	}
	digest = strings.ToLower(digest)
	h := newDigest(algorithm, digest)
	if h == nil {
		return fmt.Errorf("invalid %s digest %q", algorithm, digest)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", c.userAgent())
	client := c.httpClient()
	if c.DownloadProxy != "" {
		req.Header.Set(fetch.ExpectedDigest, algorithm+":"+digest)
		client, err = proxiedRequest(req, client, c.DownloadProxy)
		if err != nil {
			return err
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return upstreamError(url, resp.StatusCode)
	}
	return c.keep(dst, algorithm, digest, func(w io.Writer) (int64, error) {
		n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return n, err
		}
		if n > limit {
			return n, fmt.Errorf("%s: larger than %d bytes", url, limit)
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != digest {
			return n, fmt.Errorf("%s: %s mismatch: want %s, got %s", url, algorithm, digest, got)
		}
		return n, nil
	}, func() string {
		if c.DownloadProxy == "" {
			return ""
		}
		return mirrorResult(resp.Header)
	})
}
