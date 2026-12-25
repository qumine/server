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
				if err := os.CopyFS(filepath.Join(d.Path, name), os.DirFS(path)); err != nil {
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

// BDS uses literal UTF-8 values rather than Java's escaped properties.
func bedrockProperties(d *datadir.Dir, srv runtimev1.ServerConfig) error {
	const name = "server.properties"
	old, _, err := readConfig(d.Root(), name)
	if err != nil {
		return err
	}
	settings := map[string]string{"allow-list": "false"}
	for line := range strings.SplitSeq(string(old), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && !strings.HasPrefix(k, "#") {
			settings[k] = v
		}
	}
	delete(settings, "server-public-ip")
	for _, p := range srv.Properties {
		settings[p.Name] = p.Value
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
		settings["server-name"] = strings.ReplaceAll(srv.Game.MOTD, "\n", " ")
	}
	if srv.Game.Difficulty != nil {
		settings["difficulty"] = strings.ToLower(*srv.Game.Difficulty)
	}
	if srv.Game.GameMode != nil {
		settings["gamemode"] = strings.ToLower(*srv.Game.GameMode)
	}
	if seed := newWorldSeed(d, srv); seed != "" {
		settings["level-seed"] = seed
	}
	var buf strings.Builder
	for _, k := range slices.Sorted(maps.Keys(settings)) {
		fmt.Fprintf(&buf, "%s=%s\n", k, settings[k])
	}
	return writeConfig(d, name, []byte(buf.String()))
}
