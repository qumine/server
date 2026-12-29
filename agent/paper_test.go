package agent

import (
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
)

// What an image holds decides how Paper is configured, not what the
// configuration says it holds. A version or build that takes no PROXY header
// is refused before anything is written.
func TestPaperFollowsTheImage(t *testing.T) {
	for _, c := range []struct {
		name, stated, version, build string
		proxy                        runtimev1.ProxyProtocol
		file                         string // written, or "" for a refusal
	}{
		{"1.18.1 called 1.19.4", "1.19.4", "1.18.1", "216", runtimev1.ProxyProtocolV2, ""},
		{"an early 1.18.2", "1.18.2", "1.18.2", "359", runtimev1.ProxyProtocolV2, ""},
		{"a later 1.18.2", "1.18.2", "1.18.2", "360", runtimev1.ProxyProtocolV2, "paper.yml"},
		{"1.17.1 called 1.19.4", "1.19.4", "1.17.1", "411", runtimev1.ProxyProtocolNone, "paper.yml"},
		{"1.19.4 called 1.18.2", "1.18.2", "1.19.4", "550", runtimev1.ProxyProtocolV2, "config/paper-global.yml"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.file == "paper.yml" {
				writeData(t, dir, c.file, "settings:\n  velocity-support:\n    enabled: true\n")
			}
			d, err := datadir.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			opts := Options{Paths: config.Paths{AgentToken: filepath.Join(t.TempDir(), "token")}, Log: slog.New(slog.DiscardHandler), observe: func(dist.Progress) {}}
			opts.defaults()
			cfg := &runtimev1.Config{Server: runtimev1.ServerConfig{Software: runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: c.stated},
				Game: runtimev1.Game{MaxPlayers: 20}, ProxyProtocol: c.proxy}}
			files := func() (names []string) {
				_ = filepath.WalkDir(dir, func(path string, e fs.DirEntry, _ error) error {
					if !e.IsDir() && e.Name() != "host.lock" {
						names = append(names, path)
					}
					return nil
				})
				return names
			}
			before := files()
			_, err = prepare(t.Context(), opts, cfg, &runtimev1.Access{}, &config.RuntimeInfo{Type: runtimev1.SoftwarePaper, Version: c.version, Build: c.build}, d)
			if c.file == "" {
				if err == nil || !strings.Contains(err.Error(), "proxyProtocol to None") {
					t.Errorf("started: %v", err)
				}
				if after := files(); !slices.Equal(after, before) {
					t.Errorf("wrote %v", after)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(filepath.Join(dir, c.file))
			got := string(data)
			if !strings.Contains(got, "enabled: false") || strings.Contains(got, "enabled: true") || strings.Contains(got, "proxy-protocol: true") != (c.proxy == runtimev1.ProxyProtocolV2) {
				t.Errorf("%s: %s", c.file, got)
			}
		})
	}
}
