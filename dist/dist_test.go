package dist

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolve(t *testing.T) {
	f, c := newLoaderFake(t, []byte("jar"), "1.21.4")
	c.FillURL = f.srv.URL + "/fill"
	const paper = "/fill/projects/paper/versions/1.21.4"
	download := fmt.Sprintf(`"downloads":{"server:default":{"checksums":{"sha256":%q},"url":"%s/paper.jar"}}`, hexSHA256([]byte("jar")), f.srv.URL)
	f.files[paper] = `{"version":{"java":{"version":{"minimum":22}}}}`
	f.files[paper+"/builds"] = fmt.Sprintf(`[{"id":7,"channel":"BETA",%s},{"id":5,"channel":"STABLE",%[1]s},{"id":6,"channel":"STABLE",%[1]s}]`, download)
	a, err := c.Resolve(t.Context(), Vanilla, "1.21.4", "")
	if err != nil || a.Algorithm != "sha1" || a.JavaMajor != 21 || a.Build != "" {
		t.Fatalf("vanilla: %+v %v", a, err)
	}
	a, err = c.Resolve(t.Context(), Paper, "1.21.4", "")
	if err != nil || a.Build != "6" || a.Algorithm != "sha256" || a.JavaMajor != 22 {
		t.Fatalf("paper latest stable: %+v %v", a, err)
	}
	a, err = c.Resolve(t.Context(), Paper, "1.21.4", "7")
	if err != nil || a.Build != "7" {
		t.Fatalf("paper pinned: %+v %v", a, err)
	}
	if _, err := c.Resolve(t.Context(), Paper, "1.21.4", "99"); err == nil {
		t.Error("unknown build accepted")
	}
	if _, err := c.Resolve(t.Context(), Vanilla, "9.9", ""); err == nil {
		t.Error("unknown version accepted")
	}
}

// From version.json in Mojang's server jars. Include both Java transitions
// and the change to year-based versions. These are fixtures, not release targets.
var vanillaReleases = map[string]struct {
	world          int32
	protocol, java int
}{
	"1.18.2": {2975, 758, 17},
	"1.20.5": {3837, 766, 21},
	"1.21.1": {3955, 767, 21},
	"26.1":   {4786, 775, 25},
	"26.3":   {5023, 777, 25},
	"26.4":   {5136, 778, 25},
}

func TestPrepareVanilla(t *testing.T) {
	// One release per Java version, and both releases that raised it.
	for _, game := range []string{"1.18.2", "1.20.5", "26.1", "26.4"} {
		want := vanillaReleases[game]
		t.Run(game, func(t *testing.T) {
			jar := bundlerJar(game)
			_, c := newLoaderFake(t, jar, game)
			a, err := c.Resolve(t.Context(), Vanilla, game, "")
			if err != nil {
				t.Fatal(err)
			}
			if a.JavaMajor != want.java {
				t.Fatalf("catalog would build with Java %d, want %d", a.JavaMajor, want.java)
			}
			dir := t.TempDir()
			if err := c.Download(t.Context(), a, dir, io.Discard); err != nil {
				t.Fatal(err)
			}
			// Updating the game without updating the base image must fail
			// during the image build, before a customer's first launch.
			if old := map[string]string{"1.20.5": "17", "26.1": "21"}[game]; old != "" {
				t.Setenv("JAVA_VERSION", old)
				err := Prepare(t.Context(), dir, "java-is-not-run", io.Discard, io.Discard)
				if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("needs Java %d", want.java)) {
					t.Fatalf("preparing %s with Java %s: got %v, want Java %d required", game, old, err, want.java)
				}
			}
			t.Setenv("JAVA_VERSION", fmt.Sprintf("jdk-%d.0.1+8", want.java))
			if err := Prepare(t.Context(), dir, "java-is-not-run", io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			ri := readRuntime(t, dir)
			if ri.Type != "Vanilla" || ri.Version != game || ri.JavaMajor != want.java || ri.DataVersion != want.world {
				t.Fatalf("runtime.json = %+v, want Vanilla %s on Java %d with data version %d", ri, game, want.java, want.world)
			}
		})
	}
}

func TestDownloadVerifies(t *testing.T) {
	f, c := newLoaderFake(t, []byte("the jar"))
	plain := httptest.NewServer(f.srv.Config.Handler)
	defer plain.Close()
	dir := t.TempDir()
	good := hexSHA1([]byte("the jar"))
	// Only https is accepted.
	if err := c.fetchVerified(t.Context(), plain.URL+"/server.jar", "sha1", good, filepath.Join(dir, "x"), 1<<20); err == nil {
		t.Error("http accepted")
	}
	origin := f.srv.URL + "/server.jar"
	if err := c.fetchVerified(t.Context(), origin, "sha1", good, filepath.Join(dir, "server.jar"), 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := c.fetchVerified(t.Context(), origin, "sha1", strings.Repeat("0", 40), filepath.Join(dir, "bad.jar"), 1<<20); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Errorf("mismatch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bad.jar")); err == nil {
		t.Error("kept a jar with a wrong digest")
	}
}

func TestMetadataRedirects(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/moved":
			http.Redirect(w, r, "/current", http.StatusFound)
		case "/plain":
			http.Redirect(w, r, "http://example.invalid/metadata", http.StatusFound)
		default:
			_, _ = io.WriteString(w, "digest")
		}
	}))
	defer origin.Close()
	c := Client{HTTP: origin.Client()}
	if got, err := c.get(t.Context(), origin.URL+"/moved", 64); err != nil || string(got) != "digest" {
		t.Fatalf("secure redirect: %q %v", got, err)
	}
	if _, err := c.get(t.Context(), origin.URL+"/plain", 64); err == nil || !strings.Contains(err.Error(), "non-https") {
		t.Fatalf("insecure redirect: %v", err)
	}
}
