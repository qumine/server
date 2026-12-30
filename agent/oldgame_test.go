package agent

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/props"
)

// Nobody could join Minecraft 1.8.1 to 1.11.2 on amd64 with a newer Java than
// 8: their native transport can't read from a connection there.
func TestNativeTransport(t *testing.T) {
	const key = "use-native-transport"
	// A start is one start of the server: what someone wrote into
	// server.properties before it ("-" removes the line), what properties say,
	// and the value after it, "" for none.
	type start struct {
		version          string
		java             int
		byHand, property string
		want             string
	}
	for name, c := range map[string]struct {
		stated string // in the configuration, if not what is installed
		starts []start
	}{
		"1.7.10":              {starts: []start{{"1.7.10", 11, "", "", ""}}},
		"1.8":                 {starts: []start{{"1.8", 17, "", "", ""}}},
		"1.8.1-pre1":          {starts: []start{{"1.8.1-pre1", 17, "", "", "false"}}},
		"1.8.1":               {starts: []start{{"1.8.1", 17, "", "", "false"}}},
		"1.8.8":               {starts: []start{{"1.8.8", 11, "", "", "false"}}},
		"1.8.9 on Java 8":     {starts: []start{{"1.8.9", 8, "", "", ""}}},
		"1.11.2":              {starts: []start{{"1.11.2", 17, "", "", "false"}}},
		"1.12-pre1":           {starts: []start{{"1.12-pre1", 17, "", "", ""}}},
		"1.12":                {starts: []start{{"1.12", 17, "", "", ""}}},
		"26.4":                {starts: []start{{"26.4", 25, "", "", ""}}},
		"untouched elsewhere": {starts: []start{{"1.12.2", 11, "true", "", "true"}, {"1.12.2", 11, "false", "", "false"}, {"1.8.9", 8, "true", "", "true"}}},

		// The game writes true itself, so that alone is nobody's choice.
		"an existing server":  {starts: []start{{"1.8.8", 11, "true", "", "false"}, {"1.8.8", 11, "", "", "false"}, {"1.12.2", 11, "", "", ""}}},
		"up and back":         {starts: []start{{"1.8.8", 11, "", "", "false"}, {"1.12.2", 11, "", "", ""}, {"1.8.8", 11, "true", "", "false"}}},
		"a false from before": {starts: []start{{"1.8.8", 11, "false", "", "false"}, {"1.8.8", 11, "", "", "false"}, {"1.12.2", 11, "", "", "false"}}},
		"changed by hand": {starts: []start{{"1.8.8", 11, "", "", "false"}, {"1.8.8", 11, "true", "", "true"}, {"1.8.8", 11, "", "", "true"},
			{"1.12.2", 11, "", "", "true"}, {"1.8.8", 11, "", "", "true"}}},
		"changed by hand and back":  {starts: []start{{"1.8.8", 11, "", "", "false"}, {"1.8.8", 11, "true", "", "true"}, {"1.8.8", 11, "false", "", "false"}, {"1.12.2", 11, "", "", "false"}}},
		"changed before an upgrade": {starts: []start{{"1.8.8", 11, "", "", "false"}, {"1.12.2", 11, "true", "", "true"}, {"1.12.2", 11, "", "", "true"}}},
		"line removed":              {starts: []start{{"1.8.8", 11, "", "", "false"}, {"1.8.8", 11, "true", "", "true"}, {"1.8.8", 11, "-", "", "false"}, {"1.12.2", 11, "", "", ""}}},
		"properties":                {starts: []start{{"1.8.8", 11, "", "true", "true"}, {"1.12.2", 11, "", "true", "true"}}},
		"properties come and go": {starts: []start{{"1.8.8", 11, "", "", "false"}, {"1.8.8", 11, "", "true", "true"}, {"1.8.8", 11, "", "", "false"}, {"1.12.2", 11, "", "", ""},
			{"1.12.2", 11, "", "false", "false"}, {"1.12.2", 11, "", "", ""}}},

		// An image of one's own can hold another version than the configuration
		// states, and leave out its Java.
		"installed 1.8.8, stated 1.12.2": {stated: "1.12.2", starts: []start{{"1.8.8", 11, "", "", "false"}}},
		"installed 1.12.2, stated 1.8.8": {stated: "1.8.8", starts: []start{{"1.12.2", 11, "", "", ""}}},
		"no version in the image":        {stated: "1.8.8", starts: []start{{"", 11, "", "", "false"}}},
		"no Java in the image":           {starts: []start{{"1.8.8", 0, "", "", "false"}, {"1.12.2", 0, "", "", ""}}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "server.properties")
			for i, s := range c.starts {
				if s.byHand != "" {
					data, _ := os.ReadFile(file)
					p := props.Parse(data)
					p.Set(key, s.byHand)
					if s.byHand == "-" {
						p.Delete(key)
					}
					if err := os.WriteFile(file, p.Bytes(), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				cfg := &runtimev1.Config{Server: runtimev1.ServerConfig{Game: runtimev1.Game{MaxPlayers: 20},
					Software: runtimev1.Software{Type: runtimev1.SoftwareVanilla, Version: c.stated}}}
				if c.stated == "" {
					cfg.Server.Software.Version = s.version
				}
				if s.property != "" {
					cfg.Server.Properties = []runtimev1.Property{{Name: key, Value: s.property}}
				}
				opts := Options{Paths: config.Paths{AgentToken: filepath.Join(t.TempDir(), "token")}, Log: slog.New(slog.DiscardHandler), observe: func(dist.Progress) {}}
				opts.defaults()
				d, err := datadir.Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				_, err = prepare(t.Context(), opts, cfg, &runtimev1.Access{}, &config.RuntimeInfo{Type: runtimev1.SoftwareVanilla, Version: s.version, JavaMajor: s.java}, d)
				d.Close()
				if err != nil {
					t.Fatal(err)
				}
				data, _ := os.ReadFile(file)
				if got, _ := props.Parse(data).Get(key); got != s.want {
					t.Errorf("start %d with %+v: %q", i+1, s, got)
				}
				state, _ := os.ReadFile(filepath.Join(dir, datadir.StateDir, "properties.json"))
				if name == "untouched elsewhere" && strings.Contains(string(state), "ransport") {
					t.Errorf("start %d noted it: %s", i+1, state)
				}
			}
		})
	}
}
