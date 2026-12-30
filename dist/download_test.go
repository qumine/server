package dist

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/qumine/server/fetch"
)

// A cache shortens the way to a file. The file is the same without one, and a
// strict proxy stays strict.
func TestDownloadCache(t *testing.T) {
	const url = "https://www.example.com/game.jar"
	digest := hexSHA1([]byte("game"))
	direct := 0
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		direct++
		_, _ = io.WriteString(w, "game")
	}))
	defer origin.Close()
	site := origin.Client()
	site.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == "www.example.com:443" {
			address = origin.Listener.Addr().String()
		}
		return new(net.Dialer).DialContext(ctx, network, address)
	}
	answer := http.NotFound
	cached := 0
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cached++
		if r.URL.Path != "/www.example.com/game.jar" || r.Header.Get(fetch.ExpectedDigest) != "sha1:"+digest {
			t.Errorf("asked for %s with %q", r.URL.Path, r.Header.Get(fetch.ExpectedDigest))
		}
		answer(w, r)
	}))
	defer cache.Close()
	hit := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Cache", "HIT")
		_, _ = io.WriteString(w, "game")
	}
	// A file that its site doesn't deliver either isn't one that came from there.
	reports := 0
	broken := Client{HTTP: site, Cache: fetch.NewCache(cache.URL), attempts: 1, Observe: func(p Progress) {
		if p.Mirror != "" {
			reports++
		}
	}}
	if err := broken.fetchVerified(t.Context(), url, "sha1", digest, filepath.Join(t.TempDir(), "game.jar"), 2); err == nil || reports != 0 {
		t.Errorf("a failed download: %v, %d reports", err, reports)
	}
	for _, tt := range []struct {
		name           string
		answer         http.HandlerFunc
		proxy          bool
		cached, direct int
		report         string
		fails          bool
	}{
		{"from the cache", hit, false, 1, 0, "hit", false},
		{"not in the cache", http.NotFound, false, 1, 1, "fallback", false},
		{"other bytes", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "evil") }, false, 1, 1, "fallback", false},
		{"says nothing about the file", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "game") }, false, 1, 0, "", false},
		{"blocked", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Cache-Reason", "blocked")
			w.WriteHeader(http.StatusGone)
		}, false, 1, 0, "", true},
		{"a strict proxy that has it", hit, true, 1, 0, "hit", false},
		{"a strict proxy that doesn't", http.NotFound, true, 1, 0, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			direct, cached, answer = 0, 0, tt.answer
			report := ""
			c := Client{HTTP: site, Cache: fetch.NewCache(cache.URL), Observe: func(p Progress) {
				if p.Mirror != "" {
					report = p.Mirror
				}
			}}
			if tt.proxy {
				c.DownloadProxy = cache.URL
			}
			dst := filepath.Join(t.TempDir(), "game.jar")
			err := c.fetchVerified(t.Context(), url, "sha1", digest, dst, 100)
			if (err != nil) != tt.fails || cached != tt.cached || direct != tt.direct || report != tt.report {
				t.Errorf("%v; asked the cache %d times and the site %d times, reported %q", err, cached, direct, report)
			}
			got, err := os.ReadFile(dst)
			if tt.fails != os.IsNotExist(err) || !tt.fails && string(got) != "game" {
				t.Errorf("the file is %q, %v", got, err)
			}
			if left, _ := filepath.Glob(filepath.Join(filepath.Dir(dst), "*.part")); len(left) != 0 {
				t.Errorf("left %v", left)
			}
		})
	}
}
