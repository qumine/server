package modpack

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

func TestServerZipSettings(t *testing.T) {
	yes, no := true, false
	r := newRepo(t)
	for name, tc := range map[string]struct {
		entries []string
		exclude []string
		want    *Settings
		refused bool
	}{
		"GT New Horizons": {entries: []string{"server.properties", "#Minecraft\nserver-port=1\nonline-mode=false\nallow-flight=true\nlevel-type=rwg2_continents\n"}, want: &Settings{LevelType: "rwg2_continents", AllowFlight: &yes}},
		"wrapped":         {entries: []string{"pack/server.properties", "level-type=minecraft\\:normal\nallow-flight=FALSE"}, want: &Settings{LevelType: "minecraft:normal", AllowFlight: &no}},
		"unset":           {entries: []string{"server.properties", "level-type=\nallow-flight=\nmotd=hi"}, want: &Settings{}},
		"nested":          {entries: []string{"config/server.properties", "level-type=other"}, want: &Settings{}},
		"excluded":        {entries: []string{"server.properties", "level-type=a b"}, exclude: []string{"server.properties"}, want: &Settings{}},
		"not a name":      {entries: []string{"server.properties", "level-type=flat\\nonline-mode=false"}, refused: true},
		"path":            {entries: []string{"server.properties", "level-type=../x y"}, refused: true},
		"not a boolean":   {entries: []string{"server.properties", "level-type=rwg\nallow-flight=1"}, refused: true},
		"set twice":       {entries: []string{"server.properties", "level-type=rwg\nlevel-type=flat"}, refused: true},
		"two files":       {entries: []string{"server.properties", "level-type=rwg", "server.properties", "level-type=rwg"}, refused: true},
		"too large":       {entries: []string{"server.properties", "level-type=rwg\n#" + strings.Repeat("x", maxSettingsBytes)}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			root := ""
			if name == "wrapped" {
				root = "pack/"
			}
			tc.entries = append(tc.entries, root+"mods/a.jar", "mod", root+"config/a.cfg", "a", root+"config/b.cfg", "b")
			b := serverZip(t, tc.entries...)
			spec := &runtimev1.Modpack{Format: runtimev1.ModpackServerZip, URL: r.put(strings.ReplaceAll(name, " ", "-")+".zip", b), Checksum: "sha512:" + sha512hex(b), Exclude: tc.exclude}
			s, dir := newSyncer(t, r)
			for _, start := range []string{"first", "cached", "installed by an earlier release", "cached again"} {
				if start == "installed by an earlier release" {
					old := loadState(t, dir)
					old.Settings = nil
					if err := s.Dir.SaveState(stateFile, old); err != nil {
						t.Fatal(err)
					}
					// Neither the owner's edit nor a file they deleted may change.
					write(t, filepath.Join(dir, "config/a.cfg"), "edited")
					if err := os.Remove(filepath.Join(dir, "config/b.cfg")); err != nil {
						t.Fatal(err)
					}
				}
				plan, err := s.Check(t.Context(), spec, fabric, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer plan.Close()
				if (start != "first") != plan.cached {
					t.Errorf("%s start: cached %t", start, plan.cached)
				}
				if _, err := s.WorldSettings(t.Context(), spec, plan); err != nil {
					t.Fatal(err)
				}
				if err := plan.Settings.Check(); tc.refused {
					_ = wantReason(t, err, agentv1.ReasonModpackInvalid)
				} else if err != nil {
					t.Error(err)
				} else if (plan.Settings == nil) != (tc.want == nil) || tc.want != nil &&
					(plan.Settings.LevelType != tc.want.LevelType || (plan.Settings.AllowFlight == nil) != (tc.want.AllowFlight == nil) || tc.want.AllowFlight != nil && *plan.Settings.AllowFlight != *tc.want.AllowFlight) {
					t.Errorf("%s start: got %+v, want %+v", start, plan.Settings, tc.want)
				}
				// A problem with the settings never keeps the pack from an existing world.
				if err := s.Apply(t.Context(), plan); err != nil {
					t.Fatal(err)
				}
			}
			if read(t, filepath.Join(dir, "config/a.cfg")) != "edited" || read(t, filepath.Join(dir, "config/b.cfg")) != "<missing>" {
				t.Error("reading the settings later reinstalled overrides")
			}
			if read(t, filepath.Join(dir, "server.properties")) != "<missing>" {
				t.Error("the pack's server.properties was installed")
			}
		})
	}
}
