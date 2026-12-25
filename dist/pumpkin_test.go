package dist

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/qumine/server/datadir"
)

// A release outside the bundled pins is pinned by its checksum file. The pin
// alone reinstalls it, from the volume without a network, and neither a
// changed cache nor a changed release gets past it.
func TestPumpkinRelease(t *testing.T) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("Pumpkin has no executable for this architecture")
	}
	sums := hexSHA256([]byte("game")) + "  pumpkin-X64-Linux\n" + hexSHA256([]byte("game")) + "  pumpkin-ARM64-Linux\n"
	requests := 0
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch name := r.URL.EscapedPath(); {
		case name == "/api":
			fmt.Fprint(w, `[{"tag_name":"canary","prerelease":true},{"tag_name":"0.4.0+26.3-26.60","prerelease":true},{"tag_name":"0.4.0-dev+26.3-26.60"},
				{"tag_name":"0.2.9+26.3-26.51"},{"tag_name":"0.2.10+26.3-26.60"},{"tag_name":"0.5.0+26.4-26.70"}]`)
		case name == "/get/0.2.10%2B26.3-26.60/checksums.sha256":
			fmt.Fprint(w, sums)
		case strings.HasPrefix(name, "/get/0.2.10%2B26.3-26.60/pumpkin-"):
			fmt.Fprint(w, "game")
		default:
			http.NotFound(w, r)
		}
	}))
	defer host.Close()
	c := Client{HTTP: host.Client(), PumpkinURL: host.URL + "/get", PumpkinAPIURL: host.URL + "/api"}
	a, err := c.Resolve(t.Context(), Pumpkin, "26.3", "")
	if err != nil || a.Build != "0.2.10+26.3-26.60" || a.ReleaseSHA256 != hexSHA256([]byte(sums)) || a.Digest != hexSHA256([]byte("game")) {
		t.Fatalf("resolved %+v, %v", a, err)
	}
	for _, sel := range [][3]string{{"26.2", "", "no stable release"}, {"26.3", "0.5.0+26.4-26.70", "not for Minecraft 26.3"}, {"26.3", "../0.2.10", "invalid game version"}} {
		if _, err := c.Resolve(t.Context(), Pumpkin, sel[0], sel[1]); err == nil || Unverified(err) || !strings.Contains(err.Error(), sel[2]) {
			t.Fatalf("%v: %v", sel, err)
		}
	}
	// A game Pumpkin never had costs no request. The bundled pin stays first.
	requests = 0
	if _, err := c.Resolve(t.Context(), Pumpkin, "1.21.4", ""); err == nil || requests != 0 {
		t.Fatalf("%d requests, %v", requests, err)
	}
	if a, err := c.Resolve(t.Context(), Pumpkin, "26.4", ""); err != nil || a.Build != "0.3.0" || a.ReleaseSHA256 != "" || requests != 0 {
		t.Fatalf("bundled %+v, %v", a, err)
	}

	d, err := datadir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	pin := Release{Software: Pumpkin, Version: "26.3", Build: a.Build, InstallSHA256: a.ReleaseSHA256}
	install := func() error {
		work := filepath.Join(t.TempDir(), "work")
		ri, err := c.Install(t.Context(), d, pin, work, io.Discard)
		if err != nil {
			return err
		}
		got, err := os.ReadFile(filepath.Join(work, "pumpkin"))
		if err != nil || string(got) != "game" || ri.Build != pin.Build || ri.Version != "26.3" {
			t.Fatalf("installed %q as %+v, %v", got, ri, err)
		}
		return nil
	}
	if err := install(); err != nil {
		t.Fatal(err)
	}
	requests = 0
	if err := install(); err != nil || requests != 0 {
		t.Fatalf("a restart made %d requests, %v", requests, err)
	}
	for _, name := range []string{pumpkinChecksumsCache, runtimeCache} {
		if err := os.WriteFile(filepath.Join(d.Path, name), []byte("changed"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := install(); err != nil {
			t.Fatalf("damaged %s: %v", name, err)
		}
	}
	if err := os.Remove(filepath.Join(d.Path, pumpkinChecksumsCache)); err != nil {
		t.Fatal(err)
	}
	sums += "\n"
	if err := install(); err == nil {
		t.Fatal("installed a release whose checksums changed")
	}
}
