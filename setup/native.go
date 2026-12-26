package setup

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/datadir"
)

func newWorldSeed(d *datadir.Dir, srv runtimev1.ServerConfig) string {
	if b := srv.Bootstrap; b != nil && b.NewWorld != nil && !WorldExists(d.Path) {
		return b.NewWorld.Seed
	}
	return ""
}

// Bedrock uses its installation directory for both assets and user data.
// Keep the installation ephemeral and link the durable files into it.
func Bedrock(d *datadir.Dir, work string, srv runtimev1.ServerConfig) error {
	if err := bedrockProperties(d, srv); err != nil {
		return err
	}
	for _, name := range []string{"worlds", "minecraftpe", "config", "allowlist.json", "permissions.json", "server.properties"} {
		path := filepath.Join(work, name)
		info, err := d.Root().Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			switch name {
			case "worlds", "minecraftpe":
				if err := d.Root().Mkdir(name, 0755); err != nil {
					return err
				}
			case "config":
				if err := copyBedrockConfig(d, path); err != nil {
					return err
				}
			default:
				buf, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				if err := d.WriteFile(name, buf, 0644); err != nil {
					return err
				}
			}
		case err != nil:
			return err
		case name == "worlds" || name == "minecraftpe" || name == "config":
			if !info.IsDir() {
				return fmt.Errorf("Bedrock requires a directory at %s", name)
			}
		case !info.Mode().IsRegular():
			return fmt.Errorf("Bedrock requires a regular file at %s", name)
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		if err := os.Symlink(filepath.Join(d.Path, name), path); err != nil {
			return err
		}
	}
	return nil
}

// copyBedrockConfig copies the installation's config directory from src. It
// appears in the volume complete or not at all, because later starts keep
// whatever is there.
func copyBedrockConfig(d *datadir.Dir, src string) error {
	const staged = datadir.Tmp + "/bedrock-config"
	if err := d.Root().RemoveAll(staged); err != nil {
		return err
	}
	defer func() { _ = d.Root().RemoveAll(staged) }()
	if err := d.Root().MkdirAll(datadir.Tmp, 0o755); err != nil {
		return err
	}
	if err := os.CopyFS(filepath.Join(d.Path, staged), os.DirFS(src)); err != nil {
		return err
	}
	if err := datadir.SyncFS(d.Path); err != nil {
		return err
	}
	if err := d.Root().Rename(staged, "config"); err != nil {
		return err
	}
	return datadir.SyncDir(d.Path)
}

// BedrockAllowlist returns the allowlist's switch without an access file that
// sets it: the configured property, or the one in the file when the access
// file didn't set that.
func BedrockAllowlist(d *datadir.Dir, srv runtimev1.ServerConfig, inFile bool) bool {
	on, configured := false, false
	for _, p := range srv.Properties {
		if p.Name == "allow-list" {
			on, configured = p.Value == "true", true
		}
	}
	if configured || !inFile {
		return on
	}
	data, _, err := readConfig(d.Root(), "server.properties")
	return err == nil && slices.Contains(strings.Split(string(data), "\n"), "allow-list=true")
}

// bedrockPropertiesState is .qumine/properties.json on Bedrock: the values
// the last start set from the configuration.
type bedrockPropertiesState struct {
	Values map[string]string `json:"values"`
}

// BDS uses literal UTF-8 values rather than Java's escaped properties.
func bedrockProperties(d *datadir.Dir, srv runtimev1.ServerConfig) error {
	const name = "server.properties"
	old, _, err := readConfig(d.Root(), name)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	var st bedrockPropertiesState
	if err := d.LoadState(propertiesState, &st); err != nil {
		return err
	}
	settings := map[string]string{"allow-list": "false"}
	for line := range strings.SplitSeq(string(old), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		// Drop what the last start set. What is still configured is set
		// again below. A value edited since belongs to the operator.
		if set, ok := st.Values[k]; ok && v == set {
			continue
		}
		settings[k] = v
	}
	delete(settings, "server-public-ip")
	managed := map[string]string{}
	set := func(k, v string) {
		settings[k] = v
		// The line is trimmed when it is read back.
		managed[k] = strings.TrimRightFunc(v, unicode.IsSpace)
	}
	for _, p := range srv.Properties {
		set(p.Name, p.Value)
	}
	settings["server-port"] = strconv.Itoa(runtimev1.BedrockPort)
	settings["server-udp-ports"] = settings["server-port"]
	// With discovery disabled, BDS answers GET /v1/join with an empty body.
	settings["enable-lan-visibility"] = "true"
	settings["online-mode"] = "true"
	settings["level-name"] = datadir.LevelName
	delete(settings, "server-ip")
	settings["max-players"] = strconv.Itoa(int(srv.Game.MaxPlayers))
	if srv.Game.MOTD != "" {
		set("server-name", strings.ReplaceAll(srv.Game.MOTD, "\n", " "))
	}
	if srv.Game.Difficulty != nil {
		set("difficulty", strings.ToLower(*srv.Game.Difficulty))
	}
	if srv.Game.GameMode != nil {
		set("gamemode", strings.ToLower(*srv.Game.GameMode))
	}
	if seed := newWorldSeed(d, srv); seed != "" {
		settings["level-seed"] = seed
	}
	var buf strings.Builder
	for _, k := range slices.Sorted(maps.Keys(settings)) {
		fmt.Fprintf(&buf, "%s=%s\n", k, settings[k])
	}
	if err := writeConfig(d, name, []byte(buf.String())); err != nil {
		return err
	}
	// These describe the world, so they outlive the configuration.
	for _, k := range []string{"level-name", "level-seed", "level-type"} {
		delete(managed, k)
	}
	return d.SaveState(propertiesState, bedrockPropertiesState{Values: managed})
}
