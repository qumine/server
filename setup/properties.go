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
	Server  runtimev1.ServerConfig
	Access  *runtimev1.Access
	Version string
	// BrokenNativeTransport is whether the game can't read from a connection
	// on amd64 unless use-native-transport is false.
	BrokenNativeTransport bool
	// WorldExists is false only if the server is about to create its world.
	WorldExists bool
	// PackLevelType and PackAllowFlight are what a modpack asks for in a new
	// world. The configuration overrides them.
	PackLevelType   string
	PackAllowFlight *bool
	// fromPack are the values a pack set for the current world.
	fromPack map[string]string
	// previouslyManaged are the keys set from the spec last time; those no
	// longer set are removed, so the game's default applies again.
	previouslyManaged []string
	// nativeTransport is what the last start noted, see nativeTransport.
	nativeTransport string

	// keepAllowlist: Access was asserted already (access.Unchanged), so an
	// in-game /whitelist on|off stands.
	keepAllowlist bool
}

type PropertiesResult struct {
	Properties *props.Properties
	// Managed are the keys set from the spec this time.
	Managed []string
	// FromPack are the values a modpack set for the world.
	FromPack map[string]string
	// Skipped are spec.properties the runtime refused (reserved keys).
	Skipped []string
	// NativeTransport is what to note for the next start.
	NativeTransport string
}

// Whose value use-native-transport has in server.properties. Nothing is noted
// while properties set it, and for a value from before the agent touched it.
const (
	transportAgents = "agent"
	transportOwners = "owner" // someone changed the agent's
)

// nativeTransport sets use-native-transport to false for a game that needs it,
// and takes that back once the game doesn't. The game writes true itself, so a
// true counts as someone's choice only if it replaced the agent's false.
func nativeTransport(p *props.Properties, broken bool, noted string) string {
	const key = "use-native-transport"
	v, ok := p.Get(key)
	v = strings.ToLower(strings.TrimSpace(v))
	switch {
	case !ok:
		noted = ""
	case noted == transportAgents && v != "false":
		noted = transportOwners
	}
	switch {
	case noted == transportOwners:
	case noted == "" && ok && v != "true":
	case broken:
		p.Set(key, "false")
		return transportAgents
	case noted == transportAgents:
		p.Delete(key)
		return ""
	}
	return noted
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

	for _, k := range in.previouslyManaged {
		if managed[k] {
			continue
		}
		if v, ok := in.fromPack[k]; ok {
			p.Set(k, v)
		} else {
			p.Delete(k)
		}
	}
	if !managed["use-native-transport"] {
		res.NativeTransport = nativeTransport(p, in.BrokenNativeTransport, in.nativeTransport)
	}

	if !in.WorldExists && in.Server.Bootstrap != nil && in.Server.Bootstrap.NewWorld != nil {
		setNewWorld(p, in.Version, in.Server.Bootstrap.NewWorld)
	}
	res.FromPack = in.fromPack
	if !in.WorldExists {
		res.FromPack = setFromPack(p, in, managed)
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

// setFromPack applies what the modpack asks for in a new world, after removing
// what an earlier pack set for the last one. The configuration wins: with it, a
// value is still remembered, for when the configuration no longer has one.
func setFromPack(p *props.Properties, in PropertiesInput, managed map[string]bool) map[string]string {
	chosen := map[string]bool{"allow-flight": managed["allow-flight"]}
	if b := in.Server.Bootstrap; b != nil && b.NewWorld != nil {
		chosen["level-type"] = b.NewWorld.LevelType != ""
	}
	for k, old := range in.fromPack {
		if v, _ := p.Get(k); v == old && !chosen[k] {
			p.Delete(k)
		}
	}
	out := map[string]string{}
	if in.PackLevelType != "" {
		out["level-type"] = in.PackLevelType
	}
	if in.PackAllowFlight != nil {
		out["allow-flight"] = strconv.FormatBool(*in.PackAllowFlight)
	}
	for k, v := range out {
		if !chosen[k] {
			p.Set(k, v)
		}
	}
	return out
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
	Managed  []string          `json:"managed"`
	FromPack map[string]string `json:"fromPack,omitempty"`
	// NativeTransport is not among Managed: an older agent would take the
	// value back, and nobody could join again.
	NativeTransport string `json:"nativeTransport,omitempty"`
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
			return err
		}
		var st propertiesStateFile
		if err := d.LoadState(propertiesState, &st); err != nil {
			return err
		}
		in.previouslyManaged, in.fromPack, in.nativeTransport = st.Managed, st.FromPack, st.NativeTransport
		if in.keepAllowlist, err = access.Unchanged(d, in.Access); err != nil {
			return err
		}
		res = render(existing, in)
		out := res.Properties.Bytes("Minecraft server properties", "Managed by qumine-agent: reserved keys are reset on every start")
		if err := writeConfig(d, "server.properties", out); err != nil {
			return fmt.Errorf("writing server.properties: %w", err)
		}
		return d.SaveState(propertiesState, propertiesStateFile{Managed: res.Managed, FromPack: res.FromPack, NativeTransport: res.NativeTransport})
	})
	return res, err
}

// WriteEULA records the acceptance in the server configuration. The caller
// checks it.
func WriteEULA(d *datadir.Dir) error {
	content := "# Accepted in the server configuration (https://aka.ms/MinecraftEULA)\neula=true\n"
	return d.Update(func() error { return d.WriteFile("eula.txt", []byte(content), 0o644) })
}

// WorldExists reports whether the server has a world of any format. For a Java
// server, world.FindSave decides, which also tells the remains of one.
func WorldExists(dataDir string) bool {
	return slices.ContainsFunc([]string{"world/level.dat", "world/level.dat_old", "worlds/world/level.dat"}, func(name string) bool {
		return datadir.Exists(filepath.Join(dataDir, filepath.FromSlash(name)))
	})
}

// OpPermissionLevel returns op-permission-level from server.properties
// (default 4).
func OpPermissionLevel(d *datadir.Dir) int32 {
	data, err := datadir.ReadRegular(d.Root(), "server.properties", maxConfigFile)
	if err != nil {
		return 4
	}
	v, _ := props.Parse(data).Get("op-permission-level")
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 || n > 4 {
		return 4
	}
	return int32(n)
}
