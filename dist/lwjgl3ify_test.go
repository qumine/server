package dist

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

func TestResolveLwjgl3ify(t *testing.T) {
	f, c := newLoaderFake(t, []byte("game"), "1.7.10", "1.12.2")
	c.ForgeURL = f.srv.URL + "/forge"
	const v = "1.7.10-10.13.4.1614-1.7.10"
	f.files["/forge/"+v+"/forge-"+v+"-installer.jar.sha1"] = strings.Repeat("a", 40)
	for _, m := range modernForges {
		pin := runtimev1.WithLwjgl3ify(m.forge, m.lwjgl3ify)
		a, err := c.Resolve(t.Context(), Forge, m.game, pin)
		if err != nil || a.JavaMajor != 21 || a.LoaderVersion != pin || !strings.Contains(a.URL, v) {
			t.Errorf("%s: %+v, %v", pin, a, err)
		}
		// The Operator picks the image by this before anything is resolved.
		if n := (runtimev1.Software{Type: runtimev1.SoftwareForge, Version: m.game, LoaderVersion: pin}).JavaMajor(); n != m.javaMajor {
			t.Errorf("%s: Java %d, tested with %d", pin, n, m.javaMajor)
		}
	}
	if a, err := c.Resolve(t.Context(), Forge, "1.7.10", "10.13.4.1614"); err != nil || a.JavaMajor != 8 {
		t.Errorf("ordinary Forge: %+v, %v", a, err)
	}
	for _, tc := range []struct{ game, pin string }{
		{"1.7.10", "10.13.4.1614+lwjgl3ify.3.1.3"}, {"1.7.10", "10.13.4.1558+lwjgl3ify.3.1.0"}, {"1.7.10", "10.13.4.1614+lwjgl3ify.3.1"}, {"1.12.2", "14.23.5.2859+lwjgl3ify.3.1.0"},
	} {
		if _, err := c.Resolve(t.Context(), Forge, tc.game, tc.pin); err == nil || Unverified(err) {
			t.Errorf("%s with %s: %v", tc.game, tc.pin, err)
		}
	}
	if _, ok := errors.AsType[*UnsupportedLwjgl3ifyError](CheckLoader(runtimev1.Software{Type: runtimev1.SoftwareForge, Version: "1.7.10", LoaderVersion: "10.13.4.1614+lwjgl3ify.3.1.3"})); !ok {
		t.Error("an untested version isn't told apart")
	}
}

func TestPrepareLwjgl3ify(t *testing.T) {
	good := map[string]string{"forge.jar": "forge", "libraries/a/a.jar": "a"}
	m := modernForge{sha256: hexSHA256([]byte("launcher")), files: map[string]string{}, opens: []string{"java.base/java.io"}}
	for name, body := range good {
		m.files[name] = hexSHA256([]byte(body))
	}
	good[lwjgl3ifyJar] = "launcher"
	for name, change := range map[string]func(map[string]string){
		"":                                  func(map[string]string) {},
		"mismatch":                          func(f map[string]string) { f["libraries/a/a.jar"] = "b" },
		"SHA-256 mismatch":                  func(f map[string]string) { f[lwjgl3ifyJar] = "other" },
		"unexpected file: log.txt":          func(f map[string]string) { f["log.txt"] = "" },
		"left files out: libraries/a/a.jar": func(f map[string]string) { delete(f, "libraries/a/a.jar") },
	} {
		loader := filepath.Join(t.TempDir(), "loader")
		files := maps.Clone(good)
		change(files)
		for name, body := range files {
			path := filepath.Join(loader, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		argFile := filepath.Join(loader, "args.txt")
		err := m.prepare(loader, argFile)
		if name != "" {
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("got %v, want %q", err, name)
			}
			if _, err := os.Stat(argFile); err == nil {
				t.Errorf("%s: launch arguments were written", name)
			}
			continue
		}
		args, readErr := os.ReadFile(argFile)
		if err != nil || readErr != nil || !strings.HasSuffix(string(args), "\n-jar\n"+filepath.Join(loader, lwjgl3ifyJar)+"\n") {
			t.Errorf("%s, %v, %v", args, err, readErr)
		}
		// They come after the owner's own properties, and would win.
		if strings.Contains(string(args), "-Dfml.") {
			t.Errorf("the launcher overrides the owner's settings for Forge: %s", args)
		}
	}
}
