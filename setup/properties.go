// Package setup prepares the data directory before the server starts:
// eula.txt, server.properties, the Paper, Leaf, Pumpkin and Bedrock settings,
// and the managed configuration files.
package setup

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/access"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/props"
)

type PropertiesInput struct {
	Server      runtimev1.ServerConfig
	Access      *runtimev1.Access
	Version     string
	WorldExists bool
	// PreviouslyManaged are the keys set from the spec last time; those no
	// longer set are removed, so the game's default applies again.
	PreviouslyManaged []string

	// keepAllowlist: Access was asserted already (access.Unchanged), so an
	// in-game /whitelist on|off stands.
	keepAllowlist bool
}

type PropertiesResult struct {
	Properties *props.Properties
	// Managed are the keys set from the spec this time.
	Managed []string
	// Skipped are spec.properties the runtime refused (reserved keys).
	Skipped []string
}

// render applies the configuration to p, the existing
// server.properties (nil for none). Other keys are kept.
func render(p *props.Properties, in PropertiesInput) PropertiesResult {
	if p == nil {
		p = new(props.Properties)
	}
	var res PropertiesResult
	managed := map[string]bool{}
	setManaged := func(k, v string) {
		p.Set(k, v)
		managed[k] = true
	}

	g := in.Server.Game
	if g.MOTD != "" {
		setManaged("motd", g.MOTD)
	}
	// The old dedicated server reads these settings as numeric IDs.
	setting := func(name string, value *string, ids ...string) {
		if value == nil {
			return
		}
		v := strings.ToLower(*value)
		if !atLeast(in.Version, 14, 0) {
			if id := slices.Index(ids, v); id >= 0 {
				v = strconv.Itoa(id)
			}
		}
		setManaged(name, v)
	}
	setting("difficulty", g.Difficulty, "peaceful", "easy", "normal", "hard")
	setting("gamemode", g.GameMode, "survival", "creative", "adventure", "spectator")
	if g.Hardcore != nil {
		setManaged("hardcore", strconv.FormatBool(*g.Hardcore))
	}

	for _, sp := range in.Server.Properties {
		if runtimev1.ReservedProperty(sp.Name) {
			res.Skipped = append(res.Skipped, sp.Name)
			continue
		}
		setManaged(sp.Name, sp.Value)
	}

	// Enforced keys are set below, so they are never deleted here.
	for _, k := range in.PreviouslyManaged {
		if !managed[k] && (!runtimev1.ReservedProperty(k) || isOptionalTyped(k)) {
			p.Delete(k)
		}
	}

	if !in.WorldExists && in.Server.Bootstrap != nil && in.Server.Bootstrap.NewWorld != nil {
		setNewWorld(p, in.Version, in.Server.Bootstrap.NewWorld)
	}

	p.Set("max-players", strconv.Itoa(int(g.MaxPlayers)))
	p.Set("server-ip", "")
	p.Set("server-port", strconv.Itoa(runtimev1.GamePort))
	p.Set("online-mode", "true")
	p.Set("enable-rcon", "false")
	p.Set("enable-query", "false")
	p.Set("enable-jmx-monitoring", "false")
	p.Set("level-name", datadir.LevelName)
	// Off: logins come from the gateway's address, and a player whose
	// session check and game connection use different addresses (IPv6 and
	// IPv4) would be refused. online-mode authenticates every player.
	p.Set("prevent-proxy-connections", "false")
	// The gateway transfers players it held during startup back to the
	// server (transfers came with 1.20.5).
	if atLeast(in.Version, 20, 5) {
		p.Set("accepts-transfers", "true")
	} else {
		p.Delete("accepts-transfers")
	}
	if atLeast(in.Version, 21, 9) { // the management server came with 1.21.9
		p.Set("management-server-enabled", "false")
	}
	enabled, enforce := allowlistFlags(in.Access, p, in.keepAllowlist)
	p.Set("white-list", strconv.FormatBool(enabled))
	p.Set("enforce-whitelist", strconv.FormatBool(enforce))

	res.Managed = slices.Sorted(maps.Keys(managed))
	res.Properties = p
	return res
}

// setNewWorld sets what the game reads only when it generates a world.
func setNewWorld(p *props.Properties, version string, nw *runtimev1.NewWorld) {
	setOrDelete(p, "level-seed", nw.Seed)
	levelType := nw.LevelType
	if !atLeast(version, 16, 0) {
		switch levelType {
		case "minecraft:flat":
			levelType = "FLAT"
		case "minecraft:normal":
			levelType = "DEFAULT"
		case "minecraft:amplified":
			levelType = "AMPLIFIED"
		case "minecraft:large_biomes":
			levelType = "LARGEBIOMES"
		}
	}
	setOrDelete(p, "level-type", levelType)
	setOrDelete(p, "generator-settings", nw.GeneratorSettings)
	if nw.GenerateStructures != nil {
		p.Set("generate-structures", strconv.FormatBool(*nw.GenerateStructures))
	} else {
		p.Delete("generate-structures")
	}
}

func isOptionalTyped(k string) bool {
	return k == "motd" || k == "difficulty" || k == "gamemode" || k == "hardcore"
}

func setOrDelete(p *props.Properties, k, v string) {
	if v == "" {
		p.Delete(k)
		return
	}
	p.Set(k, v)
}

// Preserve an in-game /whitelist change until the desired access changes.
// enforce-whitelist has no corresponding console command.
func allowlistFlags(a *runtimev1.Access, current *props.Properties, keep bool) (enabled, enforce bool) {
	if a != nil && a.Allowlist != nil {
		enabled, enforce = a.Allowlist.Enabled, a.Allowlist.Enforce
	}
	if v, ok := current.Get("white-list"); ok && keep {
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			enabled = b
		}
	}
	return enabled, enforce
}

var releaseVersion = regexp.MustCompile(`^1\.(\d+)(?:\.(\d+))?`)

// atLeast reports whether version is 1.minor.patch or later. Versions that
// are not 1.x releases (snapshots, 26.x and later) count as later.
func atLeast(version string, minor, patch int) bool {
	m := releaseVersion.FindStringSubmatch(version)
	if m == nil {
		return true
	}
	gotMinor, _ := strconv.Atoi(m[1])
	gotPatch, _ := strconv.Atoi(m[2])
	return gotMinor > minor || gotMinor == minor && gotPatch >= patch
}

const propertiesState = "properties.json"

type propertiesStateFile struct {
	Managed []string `json:"managed"`
}

// WriteServerProperties reads the previous managed keys from the volume.
// This preserves player edits to keys the runtime has never owned.
func WriteServerProperties(d *datadir.Dir, in PropertiesInput) (PropertiesResult, error) {
	var res PropertiesResult
	err := d.Update(func() error {
		var existing *props.Properties
		data, err := datadir.ReadRegular(d.Root(), "server.properties", maxConfigFile)
		switch {
		case err == nil:
			existing = props.Parse(data)
		case !errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("reading server.properties: %w", err)
		}
		var st propertiesStateFile
		if err := d.LoadState(propertiesState, &st); err != nil {
			return err
		}
		in.PreviouslyManaged = st.Managed
		if in.keepAllowlist, err = access.Unchanged(d, in.Access); err != nil {
			return err
		}
		res = render(existing, in)
		out := res.Properties.Bytes("Minecraft server properties", "Managed by qumine-agent: reserved keys are reset on every start")
		if err := writeConfig(d, "server.properties", out); err != nil {
			return fmt.Errorf("writing server.properties: %w", err)
		}
		return d.SaveState(propertiesState, propertiesStateFile{Managed: res.Managed})
	})
	return res, err
}

// WriteEULA records the acceptance in the MinecraftServer's
// spec.eula.accepted. The caller checks it.
func WriteEULA(d *datadir.Dir) error {
	content := "# Accepted in the MinecraftServer's spec.eula (https://aka.ms/MinecraftEULA)\neula=true\n"
	return d.Update(func() error { return d.WriteFile("eula.txt", []byte(content), 0o644) })
}

func WorldExists(dataDir string) bool {
	return datadir.Exists(filepath.Join(dataDir, datadir.LevelName, "level.dat")) || datadir.Exists(filepath.Join(dataDir, "worlds", datadir.LevelName, "level.dat"))
}

// OpPermissionLevel returns op-permission-level from server.properties
// (default 4).
func OpPermissionLevel(dataDir string) int32 {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return 4
	}
	defer root.Close()
	data, err := datadir.ReadRegular(root, "server.properties", maxConfigFile)
	if err != nil {
		return 4
	}
	v, ok := props.Parse(data).Get("op-permission-level")
	if !ok {
		return 4
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 || n > 4 {
		return 4
	}
	return int32(n)
}
