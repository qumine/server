package dist

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestGeyserPins(t *testing.T) {
	src, sum, err := geyserSource("", "")
	if err != nil || src != defaultGeyserURL || sum.Algorithm != "sha256" {
		t.Fatal("invalid default release", err)
	}
	for _, bad := range [][2]string{{src, ""}, {"", defaultGeyserSum}, {strings.Replace(src, "standalone", "spigot", 1), defaultGeyserSum}, {src + "?redirect=1", defaultGeyserSum}, {src, "sha256:ff"}} {
		if _, _, err := geyserSource(bad[0], bad[1]); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestGeyserMirror(t *testing.T) {
	body := "fixture"
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pins/"+strings.TrimPrefix(defaultGeyserURL, "https://") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		fmt.Fprint(w, body)
	}))
	defer proxy.Close()
	dir := t.TempDir()
	c := Client{DownloadProxy: proxy.URL + "/pins/"}
	prepare := func() (string, error) {
		return c.PrepareGeyser(t.Context(), dir, defaultGeyserURL, fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("fixture"))))
	}
	jar, err := prepare()
	if err != nil {
		t.Fatal(err)
	}
	proxy.Close()
	if _, err := prepare(); err != nil {
		t.Fatal("cached restart", err)
	}
	if err := os.WriteFile(jar, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	body = "bad"
	bad := httptest.NewServer(proxy.Config.Handler)
	defer bad.Close()
	c.DownloadProxy = bad.URL + "/pins"
	if _, err := prepare(); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("damaged cache and wrong mirror bytes: %v", err)
	}
}
