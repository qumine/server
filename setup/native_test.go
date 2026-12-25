package setup

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/pelletier/go-toml/v2"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
)

// Only the verified package may supply the executable. The second boot
// must work offline without overwriting the level or access files.
func TestBedrockRestart(t *testing.T) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	if err := z.AddFS(fstest.MapFS{
		"bedrock_server":                  {Data: []byte("original")},
		"allowlist.json":                  {Data: []byte("[]")},
		"permissions.json":                {Data: []byte("[]")},
		"config/default/permissions.json": {Data: []byte("{}")},
	}); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/mirror/www.minecraft.net/example.zip" {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(buf.Bytes())
	}))
	defer s.Close()
	r := dist.Release{Software: dist.Bedrock, URL: "https://www.minecraft.net/example.zip", Digest: fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))}
	c := dist.Client{DownloadProxy: s.URL + "/mirror/"}
	d, err := datadir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	cfg := runtimev1.ServerConfig{Game: runtimev1.Game{MaxPlayers: 12, MOTD: "New\nworld"}, Bootstrap: &runtimev1.Bootstrap{NewWorld: &runtimev1.NewWorld{Seed: "123"}}}
	start := func(work string) error {
		if _, err := c.Install(t.Context(), d, r, work, io.Discard); err != nil {
			return err
		}
		return Bedrock(d, work, cfg)
	}
	first := filepath.Join(t.TempDir(), "work")
	if err := start(first); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if err := os.Mkdir(filepath.Join(first, "worlds", "world"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"worlds/world/level.dat": "save", "allowlist.json": "players"} {
		if err := os.WriteFile(filepath.Join(first, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	cfg.Bootstrap.NewWorld.Seed = "do-not-replace"
	cfg.Game.MaxPlayers = 24
	next := filepath.Join(t.TempDir(), "work")
	if err := start(next); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"bedrock_server": "original", "worlds/world/level.dat": "save", "allowlist.json": "players"} {
		if got := read(t, filepath.Join(next, name)); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	props := read(t, filepath.Join(next, "server.properties"))
	for _, v := range []string{"level-seed=123\n", "max-players=24\n", "server-name=New world\n", "server-udp-ports=19132\n", "online-mode=true\n"} {
		if !strings.Contains(props, v) {
			t.Errorf("missing %q in %s", v, props)
		}
	}
	if err := d.WriteFile("cache/qumine-runtime", []byte("modified"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := start(filepath.Join(t.TempDir(), "work")); err == nil {
		t.Fatal("trusted changed cache while offline")
	}
}

// A second start keeps what the owner put in the file, resets what the
// platform relies on, and gives a setting removed from the spec back to
// Pumpkin's default.
func TestPumpkinRestart(t *testing.T) {
	d, err := datadir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for name, data := range map[string]string{"world/level.dat": "save", "pumpkin.toml": `
seed = "existing"
view_distance = 7
white_list = true
[chat]
format = "mine"
[networking.java]
online_mode = false
[networking.proxy.velocity]
enabled = true
[update_checker]
enabled = true
`} {
		if err := d.WriteFile(name, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	start := func(in PumpkinInput) (map[string]any, []string) {
		t.Helper()
		skipped, err := Pumpkin(d, in)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := toml.Unmarshal([]byte(read(t, filepath.Join(d.Path, "pumpkin.toml"))), &out); err != nil {
			t.Fatal(err)
		}
		return out, skipped
	}
	check := func(out map[string]any, want map[string]any) {
		t.Helper()
		for key, w := range want {
			p := pumpkinSettings{cfg: out}
			var got any
			if section, name := p.table(key, false); section != nil {
				got = section[name]
			}
			if !reflect.DeepEqual(got, w) {
				t.Errorf("%s = %#v, want %#v", key, got, w)
			}
		}
	}
	srv := runtimev1.ServerConfig{
		Software:      runtimev1.Software{Type: runtimev1.SoftwarePumpkin, Version: "26.4"},
		Game:          runtimev1.Game{MaxPlayers: 14, MOTD: "Two\nlines"},
		Bootstrap:     &runtimev1.Bootstrap{NewWorld: &runtimev1.NewWorld{Seed: "different"}},
		Bedrock:       true,
		ProxyProtocol: runtimev1.ProxyProtocolV2,
		Properties: []runtimev1.Property{
			{Name: "networking.java.view_distance", Value: "9"}, {Name: "pvp.enabled", Value: "false"}, {Name: "tps", Value: "20"},
			{Name: "resource_pack.java.sha1", Value: "1234567890"}, {Name: "initial_enabled_packs", Value: "vanilla, trade_rebalance"},
			{Name: "networking.query.enabled", Value: "true"}, {Name: "accepts-transfers", Value: "false"},
		},
	}
	// No allowlist was ever set through the platform, so the owner's stays on.
	out, skipped := start(PumpkinInput{Server: srv, Access: &runtimev1.Access{Generation: 3}, BedrockIP: "192.0.2.1"})
	check(out, map[string]any{
		"seed": "existing", "view_distance": int64(7), "white_list": true, "chat.format": "mine",
		"networking.java.online_mode": true, "networking.java.max_players": int64(14), "networking.java.motd": "Two\nlines",
		"networking.java.view_distance": int64(9), "pvp.enabled": false, "tps": 20.0, "resource_pack.java.sha1": "1234567890",
		"initial_enabled_packs": []any{"vanilla", "trade_rebalance"}, "accepts_transfers": true,
		"networking.query.enabled": false, "networking.proxy.haproxy.enabled": true, "networking.proxy.velocity.enabled": false,
		"networking.bedrock.enabled": true, "networking.bedrock.username_prefix": ".", "networking.bedrock.motd": "Two lines",
		"networking.bedrock.nethernet.external_ip": "192.0.2.1", "update_checker.enabled": false,
	})
	if !slices.Equal(skipped, []string{"networking.query.enabled", "accepts-transfers"}) {
		t.Errorf("skipped %q", skipped)
	}

	srv.Properties, srv.Bedrock, srv.ProxyProtocol = nil, false, runtimev1.ProxyProtocolNone
	out, _ = start(PumpkinInput{Server: srv, Access: &runtimev1.Access{Generation: 4, Allowlist: &runtimev1.Allowlist{Enforce: true}}})
	check(out, map[string]any{
		"seed": "existing", "white_list": false, "enforce_whitelist": true, "networking.java.view_distance": nil, "tps": nil,
		"networking.bedrock.enabled": false, "networking.bedrock.motd": nil, "networking.proxy.enabled": false,
	})

	srv.Properties = []runtimev1.Property{{Name: "networking.java", Value: "x"}}
	if _, err := Pumpkin(d, PumpkinInput{Server: srv}); err == nil || !strings.Contains(err.Error(), "networking.java is a section") {
		t.Errorf("a setting over a section: %v", err)
	}
}

func TestNativeConfigErrorNamesFile(t *testing.T) {
	for name, apply := range map[string]func(*datadir.Dir) error{
		"pumpkin.toml":      func(d *datadir.Dir) error { _, err := Pumpkin(d, PumpkinInput{}); return err },
		"server.properties": func(d *datadir.Dir) error { return Bedrock(d, t.TempDir(), runtimev1.ServerConfig{}) },
	} {
		d := openDir(t, t.TempDir())
		if err := d.Root().Mkdir(name, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := apply(d); err == nil || !strings.Contains(err.Error(), name+": ") {
			t.Errorf("error does not name %s: %v", name, err)
		}
	}
}

func TestBedrockPropertiesNoLongerSet(t *testing.T) {
	d := openDir(t, t.TempDir())
	// Written by hand or by an agent that kept no record.
	write(t, filepath.Join(d.Path, "server.properties"), "view-distance=6\n")
	cfg := runtimev1.ServerConfig{
		Game: runtimev1.Game{MOTD: "hi ", Difficulty: new("Hard")},
		Properties: []runtimev1.Property{{Name: "tick-distance", Value: "12"}, {Name: "max-threads", Value: "8"},
			{Name: "allow-list", Value: "true"}, {Name: "level-seed", Value: "42"}},
	}
	apply := func(cfg runtimev1.ServerConfig) string {
		t.Helper()
		if err := bedrockProperties(d, cfg); err != nil {
			t.Fatal(err)
		}
		return read(t, filepath.Join(d.Path, "server.properties"))
	}
	got := apply(cfg)
	if !strings.Contains(got, "tick-distance=12\n") {
		t.Fatalf("not set: %s", got)
	}
	write(t, filepath.Join(d.Path, "server.properties"), strings.Replace(got, "max-threads=8", "max-threads=2", 1))
	got = apply(runtimev1.ServerConfig{})
	for _, k := range []string{"server-name=", "difficulty=", "tick-distance="} {
		if strings.Contains(got, k) {
			t.Errorf("%s kept once no longer set:\n%s", k, got)
		}
	}
	for _, line := range []string{"view-distance=6\n", "max-threads=2\n", "allow-list=false\n", "level-seed=42\n"} {
		if !strings.Contains(got, line) {
			t.Errorf("missing %q in:\n%s", line, got)
		}
	}
}

// A copy that stops midway must not pass for the volume's config on the
// next start.
func TestBedrockConfigCopyInterrupted(t *testing.T) {
	d := openDir(t, t.TempDir())
	const name = "config/default/permissions.json"
	install := func() string {
		work := t.TempDir()
		for file, body := range map[string]string{"allowlist.json": "[]", "permissions.json": "[]", "config/a.json": "{}", name: "{}"} {
			write(t, filepath.Join(work, file), body)
		}
		return work
	}
	broken := install()
	// CopyFS copies no named pipes.
	if err := os.Remove(filepath.Join(broken, name)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(broken, name), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Bedrock(d, broken, runtimev1.ServerConfig{}); err == nil {
		t.Fatal("want the copy to fail")
	}
	work := install()
	if err := Bedrock(d, work, runtimev1.ServerConfig{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(work, name)); got != "{}" {
		t.Errorf("%s = %q", name, got)
	}
}
