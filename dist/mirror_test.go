package dist

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestMirrorOnlyServesVerifiedPins(t *testing.T) {
	var calls atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/path/game%2B1.jar" {
			t.Errorf("unexpected upstream request %s", r.URL)
		}
		if calls.Add(1) == 1 {
			fmt.Fprint(w, "wrong")
			return
		}
		fmt.Fprint(w, "game")
	}))
	defer origin.Close()
	digest := hexSHA1([]byte("game"))
	pins := Releases{"vanilla:26.4": {Artifact: Artifact{Software: Vanilla, Version: "26.4", JavaMajor: 25, URL: origin.URL + "/path/game%2B1.jar", Algorithm: "sha1", Digest: digest}, DataVersion: 1, InstallSHA256: strings.Repeat("a", 64)}}
	dir := t.TempDir()
	mirror := func() *Mirror {
		m, err := NewMirror(dir, pins)
		if err != nil {
			t.Fatal(err)
		}
		m.client.HTTP.Transport = origin.Client().Transport
		return m
	}
	m := mirror()
	var hits, misses, failures, transferred atomic.Int64
	m.OnServe = func(result string, n int64) {
		transferred.Add(n)
		switch result {
		case "hit":
			hits.Add(1)
		case "miss":
			misses.Add(1)
		}
	}
	m.OnFetch = func(err error) {
		if err != nil {
			failures.Add(1)
		}
	}
	path := "/" + strings.TrimPrefix(origin.URL, "https://") + "/path/game%2B1.jar"
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		m.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	for _, target := range []string{path + "?token=x", "/unlisted.example/file", path + "/extra"} {
		if get(target).Code != 404 {
			t.Fatal(target)
		}
	}
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("Authorization", "Bearer x")
	w := httptest.NewRecorder()
	if m.ServeHTTP(w, r); w.Code != 404 {
		t.Fatalf("a request with credentials got %d", w.Code)
	}
	if calls.Load() != 0 || get(path).Code != 502 {
		t.Fatal("unlisted URL fetched or corrupt upload published")
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			w := get(path)
			if w.Code != 200 || w.Body.String() != "game" {
				t.Errorf("unexpected response %d %s", w.Code, w.Body)
			}
		})
	}
	wg.Wait()
	if hits.Load() != 9 || misses.Load() != 1 || failures.Load() != 1 || transferred.Load() != 40 {
		t.Errorf("cache hits %d, misses %d, failed fetches %d, bytes %d", hits.Load(), misses.Load(), failures.Load(), transferred.Load())
	}
	if calls.Load() != 2 {
		t.Fatalf("concurrent requests made %d total origin calls", calls.Load())
	}
	if err := os.WriteFile(filepath.Join(dir, "sha1-"+digest), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if w := get(path); w.Header().Get("X-Cache") != "MISS" || w.Body.String() != "game" {
		t.Fatal("corruption not repaired")
	}
	origin.Close()
	m = mirror()
	if w := get(path); w.Header().Get("X-Cache") != "HIT" || w.Body.String() != "game" {
		t.Fatal("warm restart needs network")
	}
}

// A Pod deleted during a cold start must not fail the servers waiting for the
// same file, whether its request was downloading or waiting for a slot.
func TestMirrorFillOutlivesItsRequest(t *testing.T) {
	for _, tc := range []struct {
		name        string
		queued      bool
		status      int // of the origin
		want, calls int
	}{
		{"downloading", false, 200, 200, 1},
		{"waiting for a slot", true, 200, 200, 1},
		{"failing origin", false, 503, 502, 1},
	} {
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			calls, respond := 0, make(chan struct{})
			origin := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				<-respond
				w.WriteHeader(tc.status)
				fmt.Fprint(w, "game")
			}))
			m, err := NewMirror(dir, Releases{"vanilla:26.4": {Artifact: Artifact{Software: Vanilla, Version: "26.4", JavaMajor: 25, URL: "https://files.example/game.jar", Algorithm: "sha1", Digest: hexSHA1([]byte("game"))}, DataVersion: 1, InstallSHA256: strings.Repeat("a", 64)}})
			if err != nil {
				t.Fatal(err)
			}
			m.client.HTTP.Transport = origin.Client().Transport
			var fetches []error
			m.OnFetch = func(err error) { fetches = append(fetches, err) }
			if tc.queued {
				for range cap(m.slots) {
					m.slots <- struct{}{}
				}
			}
			var wg sync.WaitGroup
			get := func(ctx context.Context) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				wg.Go(func() {
					m.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/files.example/game.jar", nil))
				})
				synctest.Wait()
				return w
			}
			first, leave := context.WithCancel(t.Context())
			get(first)
			waiters := []*httptest.ResponseRecorder{get(t.Context()), get(t.Context())}
			leave()
			synctest.Wait()
			if tc.queued {
				for range cap(m.slots) {
					<-m.slots
				}
			}
			close(respond)
			wg.Wait()
			for _, w := range waiters {
				if w.Code != tc.want {
					t.Errorf("%s: a waiting request got %d", tc.name, w.Code)
				}
			}
			if calls != tc.calls || len(fetches) != 1 || (fetches[0] == nil) != (tc.status == 200) {
				t.Errorf("%s: %d origin requests, reported %v", tc.name, calls, fetches)
			}
		})
	}
}

func TestMirrorIndex(t *testing.T) {
	pins, err := LoadReleases("../charts/server/versions.json")
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMirror(t.TempDir(), pins)
	if err != nil {
		t.Fatal(err)
	}
	f := m.files[strings.TrimPrefix(defaultGeyserURL, "https:/")]
	if f == nil || f.algorithm+":"+f.digest != defaultGeyserSum || f.limit != maxGeyserSize {
		t.Fatal("missing Geyser pin")
	}
	if f := m.files[strings.TrimPrefix(blueMapURL, "https:/")]; f == nil || f.algorithm+":"+f.digest != blueMapSum || f.limit != maxBlueMapSize {
		t.Fatal("missing BlueMap pin")
	}
	for _, l := range modernForges {
		if f := m.files[strings.TrimPrefix(l.url(), "https:/")]; f == nil || f.digest != l.sha256 {
			t.Fatalf("missing the launcher of lwjgl3ify %s", l.lwjgl3ify)
		}
	}
	for _, r := range pins {
		a, err := pins.Lookup(r.Software, r.Version)
		if err != nil {
			t.Fatal(err)
		}
		if m.files[strings.TrimPrefix(a.URL, "https:/")] == nil {
			t.Fatalf("missing %s %s", r.Software, r.Version)
		}
	}
}
