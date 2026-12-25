package dist

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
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
