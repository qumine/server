package setup

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/access"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/pumpkintoml"
)

type PumpkinInput struct {
	Server runtimev1.ServerConfig
	Access *runtimev1.Access
	// BedrockIP is the public address Bedrock clients send media to, empty
	// behind a gateway, which puts its own into the answer.
	BedrockIP string
}

const pumpkinState = "pumpkin.json"

// Pumpkin sets the configuration in pumpkin.toml, which the server reads and
// expands on every boot. Settings the user owns are kept, including the seed
// generated on first boot. Keys set from the spec last time and no longer set
// are removed, so Pumpkin fills in its default. It returns the reserved
// properties it skipped.
func Pumpkin(d *datadir.Dir, in PumpkinInput) (skipped []string, err error) {
	err = d.Update(func() error {
		cfg, err := pumpkintoml.Load(d)
		if err != nil {
			return err
		}
		var st propertiesStateFile
		if err := d.LoadState(pumpkinState, &st); err != nil {
			return err
		}
		allowlist, err := access.PumpkinAllowlist(d, in.Access)
		if err != nil {
			return err
		}
		p := pumpkinSettings{cfg: cfg}
		p.spec(in.Server)
		for _, k := range st.Managed {
			if !slices.Contains(p.managed, k) {
				p.delete(k)
			}
		}
		if seed := newWorldSeed(d, in.Server); seed != "" {
			p.set("seed", seed)
		}
		if allowlist != nil {
			p.set("white_list", *allowlist)
		}
		if in.Access != nil && in.Access.Allowlist != nil {
			p.set("enforce_whitelist", in.Access.Allowlist.Enforce)
		}
		p.enforce(in)
		if p.err != nil {
			return fmt.Errorf("%s: %w", pumpkintoml.File, p.err)
		}
		if err := pumpkintoml.Save(d, cfg); err != nil {
			return err
		}
		skipped = p.skipped
		slices.Sort(p.managed)
		return d.SaveState(pumpkinState, propertiesStateFile{Managed: p.managed})
	})
	return skipped, err
}

// pumpkinSettings edits a parsed pumpkin.toml by dotted key and keeps the
// first error.
type pumpkinSettings struct {
	cfg              map[string]any
	managed, skipped []string
	err              error
}

// table returns the section of key and the key's last segment. Without
// create, a missing section is nil.
func (p *pumpkinSettings) table(key string, create bool) (map[string]any, string) {
	path := strings.Split(key, ".")
	t := p.cfg
	for i, name := range path[:len(path)-1] {
		next, ok := t[name].(map[string]any)
		if !ok {
			if !create {
				return nil, ""
			}
			if t[name] != nil {
				p.err = cmp.Or(p.err, fmt.Errorf("%s must be a table", strings.Join(path[:i+1], ".")))
				return nil, ""
			}
			next = map[string]any{}
			t[name] = next
		}
		t = next
	}
	return t, path[len(path)-1]
}

func (p *pumpkinSettings) set(key string, v any) {
	t, name := p.table(key, true)
	if t == nil {
		return
	}
	if _, section := t[name].(map[string]any); section {
		p.err = cmp.Or(p.err, fmt.Errorf("%s is a section, not a setting", key))
		return
	}
	t[name] = v
}

func (p *pumpkinSettings) delete(key string) {
	if t, name := p.table(key, false); t != nil {
		delete(t, name)
	}
}

// spec sets what the owner may leave out.
func (p *pumpkinSettings) spec(srv runtimev1.ServerConfig) {
	manage := func(key string, v any) {
		p.set(key, v)
		p.managed = append(p.managed, key)
	}
	g := srv.Game
	if g.MOTD != "" {
		manage("networking.java.motd", g.MOTD)
		if srv.Bedrock {
			manage("networking.bedrock.motd", strings.ReplaceAll(g.MOTD, "\n", " "))
		}
	}
	if g.Difficulty != nil {
		// Pumpkin 0.3.0 ignores it: the agent also runs /difficulty.
		manage("default_difficulty", *g.Difficulty)
	}
	if g.GameMode != nil {
		manage("default_gamemode", *g.GameMode)
	}
	if g.Hardcore != nil {
		manage("hardcore", *g.Hardcore)
	}
	for _, prop := range srv.Properties {
		if runtimev1.ReservedPumpkinProperty(prop.Name) {
			p.skipped = append(p.skipped, prop.Name)
			continue
		}
		manage(prop.Name, pumpkinValue(prop.Name, prop.Value))
	}
}

// enforce sets what the platform relies on, whatever the file says.
func (p *pumpkinSettings) enforce(in PumpkinInput) {
	srv := in.Server
	proxied := srv.ProxyProtocol == runtimev1.ProxyProtocolV2
	p.set("default_level_name", datadir.LevelName)
	// The gateway transfers players it held during startup back to the server.
	p.delete("accepts-transfers")
	p.set("accepts_transfers", true)

	p.set("networking.java.enabled", true)
	p.set("networking.java.address", fmt.Sprintf("0.0.0.0:%d", runtimev1.GamePort))
	p.set("networking.java.online_mode", true)
	p.set("networking.java.encryption", true)
	p.set("networking.java.authentication.enabled", true)
	p.set("networking.java.max_players", srv.Game.MaxPlayers)

	p.set("networking.bedrock.enabled", srv.Bedrock)
	if srv.Bedrock {
		p.set("networking.bedrock.online_mode", true)
		p.set("networking.bedrock.authentication.enabled", true)
		p.set("networking.bedrock.max_players", srv.Game.MaxPlayers)
		// As with Floodgate, so a Bedrock player can't take a Java player's
		// name, and commands can name them.
		p.set("networking.bedrock.username_prefix", ".")
		p.set("networking.bedrock.replace_username_spaces", true)
		p.set("networking.bedrock.nethernet.enabled", true)
		p.set("networking.bedrock.nethernet.address", fmt.Sprintf("0.0.0.0:%d", runtimev1.BedrockPort))
		p.set("networking.bedrock.nethernet.external_ip", in.BedrockIP)
		p.set("networking.bedrock.nethernet.identity_key", "nethernet-key.der")
	}

	p.set("networking.management.enabled", false)
	p.set("networking.query.enabled", false)
	p.set("networking.proxy.enabled", proxied)
	p.set("networking.proxy.haproxy.enabled", proxied)
	if proxied {
		// The section's switch would also turn on a forwarding mode left on,
		// which takes a player's identity from the connection.
		for _, name := range []string{"velocity", "bungeecord", "vine"} {
			p.set("networking.proxy."+name+".enabled", false)
		}
	}
	p.set("telemetry.enabled", false)
	// It tells operators about releases that only the platform can install.
	p.set("update_checker.enabled", false)
	p.set("commands.use_console", true)
	p.set("commands.use_tty", false)
	p.set("logging.color", false)
}

// Pumpkin drops a value of the wrong type and uses its default, so settings
// whose type a value doesn't show are listed here.
var (
	pumpkinStrings = []string{
		"favicon_path", "status_contact_details", "world.lighting", "world.chunk.compression.algorithm", "chat.format",
		"resource_pack.java.url", "resource_pack.java.sha1", "resource_pack.java.prompt_message",
		"networking.java.packet_limiter.kick_message", "networking.bedrock.packet_limiter.kick_message",
	}
	pumpkinFloats = []string{
		"tps", "world.entity_islands.unaudited_reach", "world.entity_islands.knockback_reach",
		"networking.java.packet_limiter.max_packet_rate", "networking.java.packet_limiter.burst_capacity",
		"networking.bedrock.packet_limiter.max_packet_rate", "networking.bedrock.packet_limiter.burst_capacity",
		"networking.java.book_size.total_multiplier",
	}
	// Comma-separated, as in server.properties.
	pumpkinLists = []string{"initial_enabled_packs", "initial_disabled_packs", "plugins.allowed_permissions", "plugins.blocked_permissions"}
)

// pumpkinValue types a value: true and false are booleans, plain numbers are
// numbers and anything else is text, except for the settings listed above.
func pumpkinValue(key, value string) any {
	v := strings.TrimSpace(value)
	switch {
	case slices.Contains(pumpkinStrings, key) || strings.HasPrefix(key, "server_links.") && key != "server_links.enabled":
		return value
	case slices.Contains(pumpkinLists, key):
		list := []string{}
		for s := range strings.SplitSeq(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				list = append(list, s)
			}
		}
		return list
	case v == "true" || v == "false":
		return v == "true"
	case !scalarNumber.MatchString(v):
		return value
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && !slices.Contains(pumpkinFloats, key) {
		return n
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	return value
}

// PumpkinOpLevel is the level /op grants (default 4).
func PumpkinOpLevel(d *datadir.Dir) int32 {
	cfg, err := pumpkintoml.Load(d)
	if err != nil {
		return 4
	}
	if n, ok := cfg["op_permission_level"].(int64); ok && n >= 1 && n <= 4 {
		return int32(n)
	}
	return 4
}
