package fetch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const cachedURL = "https://files.example.org/a%2Bb/server.jar"

func cachedFile(content string) CachedFile {
	sum := sha256.Sum256([]byte(content))
	return CachedFile{URL: cachedURL, Digest: "sha256:" + hex.EncodeToString(sum[:]), MaxBytes: 10 << 20}
}

// inCache runs test with a cache that answers with h, inside a synctest bubble.
func inCache(t *testing.T, h http.HandlerFunc, test func(t *testing.T, c *Cache, asked func() int)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		var asked atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked.Add(1); h(w, r) }))
		c := NewCache("http://cache.example/base/")
		dial := srv.Client().Transport.(*http.Transport).DialContext
		c.client.Transport.(*http.Transport).DialContext = dial
		test(t, c, func() int { return int(asked.Load()) })
	})
}

func TestCacheDelivers(t *testing.T) {
	inCache(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/base/files.example.org/a%2Bb/server.jar" || r.Header.Get(ExpectedDigest) != cachedFile("game").Digest {
			t.Errorf("asked for %s with %q", r.URL.EscapedPath(), r.Header.Get(ExpectedDigest))
		}
		w.Header().Set("X-Cache", "HIT")
		_, _ = io.WriteString(w, "game")
	}, func(t *testing.T, c *Cache, _ func() int) {
		// The same request can be made again.
		file := cachedFile("game")
		for range 2 {
			var got strings.Builder
			if n, result, err := c.Get(t.Context(), file, &got); err != nil || n != 4 || result != "hit" || got.String() != "game" {
				t.Errorf("got %q, %d bytes, %q, %v", got.String(), n, result, err)
			}
		}
	})
}

// Whatever a cache does, the server gets its answer soon and goes on without
// it. Only faults of the cache itself count against it.
func TestCacheFails(t *testing.T) {
	hang := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	reason := func(status int, why string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Cache-Reason", why)
			w.WriteHeader(status)
		}
	}
	send := func(first string, every time.Duration) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			for range 1000 {
				if _, err := io.WriteString(w, first); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(every):
				}
			}
		}
	}
	for _, tt := range []struct {
		name  string
		h     http.HandlerFunc
		err   error
		fault bool
		after time.Duration
	}{
		{"never answers", hang, ErrNotCached, true, cacheAnswer},
		{"stops in the middle", send("x", time.Hour), ErrNotCached, true, cacheStall},
		{"drips", send("x", cacheStall-time.Second), ErrNotCached, true, cacheFile},
		{"other bytes", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "evil") }, ErrNotCached, true, 0},
		{"more bytes than allowed", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, 11<<20)) }, ErrNotCached, true, 0},
		{"a redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }, ErrNotCached, true, 0},
		{"a broken proxy", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, ErrNotCached, true, 0},
		{"not its source", http.NotFound, ErrNotCached, false, 0},
		{"busy", reason(503, "busy"), ErrNotCached, false, 0},
		{"the site is down", reason(502, "unavailable"), ErrNotCached, false, 0},
		{"blocked", reason(410, "blocked"), ErrBlocked, false, 0},
		{"gone, says something else", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusGone) }, ErrNotCached, true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inCache(t, tt.h, func(t *testing.T, c *Cache, asked func() int) {
				for i := range 3 {
					start := time.Now()
					_, _, err := c.Get(t.Context(), cachedFile("game"), io.Discard)
					want, after := tt.err, tt.after
					if tt.fault && (i >= cacheFaults || time.Duration(i)*tt.after >= cacheLost) {
						want, after = ErrNotCached, 0
					}
					if !errors.Is(err, want) || time.Since(start) != after {
						t.Errorf("try %d: %v after %s, want %v after %s", i, err, time.Since(start), want, after)
					}
				}
				most := 3
				if tt.fault {
					most = cacheFaults
				}
				if asked() > most {
					t.Errorf("asked %d times", asked())
				}
			})
		})
	}
}

// Files that each come, but slowly, must not use up the time of a start either.
func TestCacheIsSlow(t *testing.T) {
	for _, wait := range []time.Duration{100 * time.Millisecond, 2 * time.Second, cacheAnswer - time.Second} {
		inCache(t, func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(wait)
			_, _ = io.WriteString(w, "game")
		}, func(t *testing.T, c *Cache, _ func() int) {
			start, got := time.Now(), 0
			for range 5000 {
				if _, _, err := c.Get(t.Context(), cachedFile("game"), io.Discard); err == nil {
					got++
				}
			}
			if took := time.Since(start); got == 0 || took > cacheLost {
				t.Errorf("%d files with %s each took %s", got, wait, took)
			}
		})
	}
}

// Large files may take their time, if they come fast enough.
func TestCacheLargeFiles(t *testing.T) {
	large := strings.Repeat("x", 8<<20)
	inCache(t, func(w http.ResponseWriter, _ *http.Request) {
		for part := range 4 {
			time.Sleep(400 * time.Millisecond)
			_, _ = io.WriteString(w, large[part*2<<20:(part+1)*2<<20])
			w.(http.Flusher).Flush()
		}
	}, func(t *testing.T, c *Cache, _ func() int) {
		for i := range 100 {
			if _, _, err := c.Get(t.Context(), cachedFile(large), io.Discard); err != nil {
				t.Fatalf("file %d: %v, %s lost", i, err, c.lost)
			}
		}
	})
}

func TestCacheAfterCancel(t *testing.T) {
	inCache(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, func(t *testing.T, c *Cache, _ func() int) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, _, err := c.Get(ctx, cachedFile("game"), io.Discard); !errors.Is(err, context.DeadlineExceeded) || c.faults != 0 {
			t.Errorf("%v, %d faults", err, c.faults)
		}
	})
}

// Private addresses and those with a secret stay between the server and their
// site.
func TestCacheTarget(t *testing.T) {
	c := NewCache("http://cache.example")
	for raw, want := range map[string]string{
		cachedURL:                    "http://cache.example/files.example.org/a%2Bb/server.jar",
		"http://files.example.org/x": "", "https://files.example.org/x?key=secret": "", "https://user:pw@files.example.org/x": "",
		"https://files.example.org:8444/x": "", "https://packs.games.svc/x": "", "https://packs.games.svc.cluster.local/x": "",
		"https://10.0.0.1/x": "", "https://[2001:db8::1]/x": "", "https://localhost/x": "", "https://files/x": "", "https://files.example.org/": "", "": "",
	} {
		got := ""
		if u := c.target(raw); u != nil {
			got = u.String()
		}
		if got != want {
			t.Errorf("%q goes to %q, want %q", raw, got, want)
		}
	}
	for _, base := range []string{"", "cache.example", "ftp://cache.example", "http://user@cache.example", "http://cache.example/?x", "http://"} {
		if NewCache(base) != nil {
			t.Errorf("%q is a cache", base)
		}
	}
	if _, _, err := (*Cache)(nil).Get(t.Context(), cachedFile("x"), io.Discard); !errors.Is(err, ErrNotAsked) || !errors.Is(err, ErrNotCached) {
		t.Errorf("no cache: %v", err)
	}
}
