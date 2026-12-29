package dist

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Mirror is a read-through cache of the exact public objects in a trusted
// release manifest. Its cache directory must be private to one replica.
type Mirror struct {
	// Set hooks before serving. A single fetch can satisfy many concurrent lookups.
	OnFetch func(error)
	OnServe func(result string, bytes int64)
	dir     string
	files   map[string]*mirrorFile
	client  Client
	slots   chan struct{}
}

type mirrorFile struct {
	url, algorithm, digest string
	limit                  int64
	mu                     sync.Mutex
	filling                chan struct{}
	verified               os.FileInfo
}

// NewMirror indexes only pinned inputs. No request can supply an upstream URL.
func NewMirror(dir string, pins Releases) (*Mirror, error) {
	if dir == "" || len(pins) == 0 {
		return nil, errors.New("a cache directory and release pins are required")
	}
	m := &Mirror{dir: dir, files: map[string]*mirrorFile{}, slots: make(chan struct{}, 4)}
	// Nothing from an inbound request is copied upstream.
	m.client.HTTP = &http.Client{Timeout: 8 * time.Minute}
	// Agents repeat a failed request themselves.
	m.client.attempts = 1
	index := mirrorIndex{paths: m.files, digests: map[string]*mirrorFile{}}
	if err := index.add(defaultGeyserURL, "sha256", strings.TrimPrefix(defaultGeyserSum, "sha256:"), maxGeyserSize); err != nil {
		return nil, err
	}
	if err := index.add(blueMapURL, "sha256", strings.TrimPrefix(blueMapSum, "sha256:"), maxBlueMapSize); err != nil {
		return nil, err
	}
	for _, m := range modernForges {
		if err := index.add(m.url(), "sha256", m.sha256, maxLwjgl3ifySize); err != nil {
			return nil, err
		}
	}
	for key, pin := range pins {
		r, err := pins.lookup(pin.Software, pin.Version, key)
		if err != nil {
			return nil, err
		}
		if err := index.addRelease(r); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return m, nil
}

// mirrorIndex collects pinned files by request path. Files with the same
// digest share one entry, and so one download.
type mirrorIndex struct {
	paths, digests map[string]*mirrorFile
}

func (ix mirrorIndex) add(origin, alg, digest string, limit int64) error {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return errors.New("invalid public artifact URL")
	}
	if newDigest(alg, digest) == nil {
		return errors.New("invalid artifact digest")
	}
	id := alg + "-" + digest
	f := ix.digests[id]
	if f == nil {
		f = &mirrorFile{url: origin, algorithm: alg, digest: digest, limit: limit}
		ix.digests[id] = f
	}
	key := "/" + u.Host + u.EscapedPath()
	if other := ix.paths[key]; other != nil && other != f {
		return fmt.Errorf("conflicting pins for %s", key)
	}
	ix.paths[key] = f
	return nil
}

// addRelease adds every file an installation of r downloads.
func (ix mirrorIndex) addRelease(r Release) error {
	native := r.Runtime() == "native"
	limit := int64(1 << 30)
	if native {
		limit = maxPackage
	}
	if err := ix.add(r.URL, r.Algorithm, r.Digest, limit); err != nil {
		return err
	}
	if r.Software == Pumpkin {
		for _, arch := range []string{"amd64", "arm64"} {
			a, err := pinnedFor(Pumpkin, r.Version, r.Build, arch)
			if err != nil {
				return err
			}
			if err := ix.add(a.URL, a.Algorithm, a.Digest, limit); err != nil {
				return err
			}
		}
	}
	if wantsFMLLibraries(r.Software, r.Version) {
		if err := ix.add(fmlNamesURL, "sha256", fmlNamesSHA256, 1<<20); err != nil {
			return err
		}
	}
	if r.GameURL != "" {
		if err := ix.add(r.GameURL, "sha1", r.GameSHA1, 1<<30); err != nil {
			return err
		}
	}
	for _, lib := range r.Libraries {
		if err := ix.add(lib.URL, lib.Algorithm, lib.Digest, maxLibrarySize); err != nil {
			return err
		}
	}
	if origin, digest := legacyLogging(r.Version); origin != "" && !native {
		return ix.add(origin, "sha256", digest, 1<<20)
	}
	return nil
}

func (m *Mirror) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.RequestURI() == "/healthz" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	f := m.files[r.URL.RequestURI()]
	if f == nil || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		http.NotFound(w, r)
		return
	}
	var response countedResponse
	result := "error"
	if m.OnServe != nil {
		defer func() { m.OnServe(result, response.bytes) }()
	}
	path := filepath.Join(m.dir, f.algorithm+"-"+f.digest)
	hit, err := m.ensure(r.Context(), f, path)
	if err != nil {
		http.Error(w, "verified artifact unavailable", http.StatusBadGateway)
		return
	}
	file, err := os.Open(path)
	if err != nil {
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", "\""+f.algorithm+"-"+f.digest+"\"")
	result = "miss"
	w.Header().Set("X-Cache", "MISS")
	if hit {
		result = "hit"
		w.Header().Set("X-Cache", "HIT")
	}
	if m.OnServe != nil {
		response.ResponseWriter = w
		w = &response
	}
	http.ServeContent(w, r, "artifact", time.Time{}, file)
}

type countedResponse struct {
	http.ResponseWriter
	bytes int64
}

func (w *countedResponse) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

// Preserve net/http's sendfile path on large cache hits.
func (w *countedResponse) ReadFrom(src io.Reader) (int64, error) {
	n, err := io.Copy(w.ResponseWriter, src)
	w.bytes += n
	return n, err
}

// Do not queue duplicate downloads behind a failed fill. All its current
// waiters get the same result and a subsequent independent request can retry.
func (m *Mirror) ensure(ctx context.Context, f *mirrorFile, path string) (bool, error) {
	f.mu.Lock()
	if ch := f.filling; ch != nil {
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-ch:
			f.mu.Lock()
			ok := f.verified != nil
			f.mu.Unlock()
			if !ok {
				return false, errors.New("cache fill failed")
			}
			return true, nil
		}
	}
	st, err := os.Lstat(path)
	if err == nil && f.verified != nil && os.SameFile(st, f.verified) && st.Size() == f.verified.Size() && st.ModTime().Equal(f.verified.ModTime()) {
		f.mu.Unlock()
		return true, nil
	}
	f.verified = nil
	f.filling = make(chan struct{})
	f.mu.Unlock()
	defer func() { f.mu.Lock(); close(f.filling); f.filling = nil; f.mu.Unlock() }()
	// Others wait for this fill, so it outlives the request that started it.
	// The client's timeout bounds each one, and with it the wait for a slot.
	ctx = context.WithoutCancel(ctx)
	m.slots <- struct{}{}
	defer func() { <-m.slots }()
	hit := err == nil && st.Mode().IsRegular() && st.Size() <= f.limit && verifyFile(path, f.digest) == nil
	if !hit {
		err = m.client.fetchVerified(ctx, f.url, f.algorithm, f.digest, path, f.limit)
		if m.OnFetch != nil {
			m.OnFetch(err)
		}
		if err != nil {
			return false, err
		}
		st, err = os.Stat(path)
		if err != nil {
			return false, err
		}
	}
	f.mu.Lock()
	f.verified = st
	f.mu.Unlock()
	return hit, nil
}
