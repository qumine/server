package dist

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qumine/server/datadir"
)

// The mirror supplies public bytes. The lock shipped in the image, not
// the cache or the mirror, decides which bytes the agent may launch.
func TestJavaInstallCache(t *testing.T) {
	t.Setenv("JAVA_VERSION", "jdk-25.0.1+8")
	jar := bundlerJar(t, filepath.Join(t.TempDir(), "jar"), "26.4")
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/pins/upstream.example/26.4%2B1.jar" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Cache", "MISS")
		_, _ = w.Write(jar)
	}))
	defer mirror.Close()
	c := Client{DownloadProxy: mirror.URL + "/pins/"}
	r := Release{Software: Vanilla, Version: "26.4", JavaMajor: 25, URL: "https://upstream.example/26.4%2B1.jar", Algorithm: "sha1", Digest: hexSHA1(jar)}
	d, err := datadir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	work := filepath.Join(t.TempDir(), "runtime")
	ri, sum, err := c.InstallJava(t.Context(), &r.Artifact, work, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	r.InstallSHA256, r.DataVersion = sum, ri.DataVersion
	var cache, source, mirrorResult string
	var bytes int64
	c.Observe = func(p Progress) {
		if p.Cache != "" {
			cache = p.Cache
		}
		if p.Source != "" {
			source = p.Source
		}
		if p.Verified {
			mirrorResult = p.Mirror
			bytes += p.Bytes
		}
	}
	start := func() error {
		cache, source, mirrorResult, bytes = "", "", "", 0
		if err := os.RemoveAll(work); err != nil {
			t.Fatal(err)
		}
		got, err := c.Install(t.Context(), d, r, work, io.Discard)
		if err == nil && *ri != *got {
			t.Fatalf("changed launch after install: %+v", got)
		}
		return err
	}
	if err := start(); err != nil {
		t.Fatal(err)
	}
	if cache != "empty" || source != "mirror" || mirrorResult != "miss" || bytes != int64(len(jar)) {
		t.Fatalf("cold install: %s %s %s %d", cache, source, mirrorResult, bytes)
	}
	r.InstallSHA256 = strings.Repeat("0", 64)
	if err := start(); err == nil || !strings.Contains(err.Error(), "installation SHA-256 mismatch") {
		t.Fatalf("accepted an unpinned install: %v", err)
	}
	if cache != "mismatch" {
		t.Errorf("cache=%q", cache)
	}
	mirror.Close()
	r.InstallSHA256 = sum
	if err := start(); err != nil {
		t.Fatalf("previous install must still work offline: %v", err)
	}
	if cache != "verified" || source != "cache" || bytes != 0 {
		t.Errorf("warm install: %s %s %d", cache, source, bytes)
	}
	if data, err := os.ReadFile(ri.ServerJar); err != nil || hexSHA1(data) != r.Digest {
		t.Fatalf("did not restore the server jar: %v", err)
	}
}

// Unbundled pins re-derive their trusted input checksums. A damaged library
// must be the only file fetched, and the private copy must be pristine.
func TestUnlistedLoaderVerifiesSourceCache(t *testing.T) {
	t.Setenv("JAVA_VERSION", "jdk-21.0.1+12")
	jar := bundlerJar(t, filepath.Join(t.TempDir(), "server.jar"), "1.21.1")
	fake, c := newLoaderFake(t, jar, "1.21.1")
	fake.fabric("1.21.1", "0.18.2", true)
	a, err := c.Resolve(t.Context(), Fabric, "1.21.1", "0.18.2")
	if err != nil {
		t.Fatal(err)
	}
	d, err := datadir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	work := filepath.Join(t.TempDir(), "runtime")
	run := func(wantCache string, wantDownloads int) {
		t.Helper()
		if err := os.RemoveAll(work); err != nil {
			t.Fatal(err)
		}
		var downloads int
		var cache string
		c.Observe = func(p Progress) {
			if p.Cache != "" {
				cache = p.Cache
			}
			if p.Verified {
				downloads++
			}
		}
		ri, err := c.InstallUpstream(t.Context(), d, *a, work, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if ri.LoaderVersion != "0.18.2" || ri.DataVersion != 3955 || cache != wantCache || downloads != wantDownloads {
			t.Fatalf("%+v cache %q, downloads %d", ri, cache, downloads)
		}
		lib := a.Libraries[0]
		data, err := os.ReadFile(filepath.Join(work, libraryDir, lib.Path))
		if err != nil || hexSHA256(data) != lib.Digest {
			t.Fatalf("library checksum changed: %v", err)
		}
	}
	run("empty", 1+len(a.Libraries))
	c.DownloadProxy = "http://127.0.0.1:1"
	run("verified", 0)
	c.DownloadProxy = ""
	lib := a.Libraries[0]
	if err := d.WriteFile(inputsDir+"/"+lib.Algorithm+"-"+lib.Digest, []byte("changed"), 0644); err != nil {
		t.Fatal(err)
	}
	run("mismatch", 1)
}
