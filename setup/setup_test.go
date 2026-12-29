package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/access"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/props"
)

// write creates path with its parents.
func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, p *props.Properties, k string) string {
	t.Helper()
	v, ok := p.Get(k)
	if !ok {
		t.Fatalf("%s is not set", k)
	}
	return v
}

func TestRenderEnforcesManagedKeys(t *testing.T) {
	existing := props.Parse([]byte("online-mode=false\nserver-port=1234\nenable-rcon=true\nrcon.password=x\nlevel-name=other\n" +
		"view-distance=12\ncustom-key=kept\nmotd=old\n"))
	in := PropertiesInput{
		Server: runtimev1.ServerConfig{
			Software: runtimev1.Software{Type: runtimev1.SoftwarePaper, Version: "26.3"},
			Game: runtimev1.Game{MOTD: "§aHello\nworld", MaxPlayers: 50, Difficulty: new("Hard"),
				GameMode: new("Creative"), Hardcore: new(false)},
			Properties: []runtimev1.Property{
				{Name: "spawn-protection", Value: "0"},
				{Name: "online-mode", Value: "false"},        // reserved: ignored
				{Name: "server-port", Value: "1"},            // reserved: ignored
				{Name: "rcon.port", Value: "1"},              // reserved: ignored
				{Name: "management-server-port", Value: "1"}, // reserved: ignored
				{Name: "view-distance", Value: "8"},
			},
			ProxyProtocol: runtimev1.ProxyProtocolV2,
		},
		Access:  &runtimev1.Access{Allowlist: &runtimev1.Allowlist{Enabled: true, Enforce: true}},
		Version: "26.3",
	}
	res := render(existing, in)
	p := res.Properties
	want := map[string]string{
		"online-mode": "true", "server-port": "25565", "server-ip": "", "enable-rcon": "false", "enable-query": "false",
		"enable-jmx-monitoring": "false", "level-name": "world", "management-server-enabled": "false",
		"prevent-proxy-connections": "false", "white-list": "true", "enforce-whitelist": "true",
		"motd": "§aHello\nworld", "max-players": "50", "difficulty": "hard", "gamemode": "creative", "hardcore": "false",
		"spawn-protection": "0", "view-distance": "8", "custom-key": "kept",
	}
	for k, v := range want {
		if got := get(t, p, k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if got := strings.Join(res.Skipped, ","); got != "online-mode,server-port,rcon.port,management-server-port" {
		t.Errorf("skipped = %s", got)
	}
}

// Older Minecraft versions must not receive settings they do not support.
func TestVersionedProperties(t *testing.T) {
	old := render(nil, PropertiesInput{Version: "1.8", Server: runtimev1.ServerConfig{Game: runtimev1.Game{Difficulty: new("Hard"), GameMode: new("Creative")}, Bootstrap: &runtimev1.Bootstrap{NewWorld: &runtimev1.NewWorld{LevelType: "minecraft:flat"}}}}).Properties
	if get(t, old, "gamemode") != "1" || get(t, old, "difficulty") != "3" || get(t, old, "level-type") != "FLAT" {
		t.Error("Minecraft 1.8 requires numeric modes and legacy world presets")
	}

	for _, tc := range []struct {
		version               string
		transfers, management string // empty means absent
	}{
		{"1.20.4", "", ""},
		{"1.20.5", "true", ""},
		{"1.21.8", "true", ""},
		{"1.21.9", "true", "false"},
		{"25w31a", "true", "false"},
		{"26.1", "true", "false"},
	} {
		in := PropertiesInput{Version: tc.version}
		in.Server.Properties = []runtimev1.Property{{Name: "accepts-transfers", Value: "false"}}
		// An imported properties file can already contain this setting.
		p := render(props.Parse([]byte("accepts-transfers=false\n")), in).Properties
		for key, want := range map[string]string{"accepts-transfers": tc.transfers, "management-server-enabled": tc.management} {
			if got, ok := p.Get(key); ok != (want != "") || got != want {
				t.Errorf("Minecraft %s: %s = %q (present %t), want %q", tc.version, key, got, ok, want)
			}
		}
	}
}

func TestNewWorldOnlyWithoutWorld(t *testing.T) {
	nw := &runtimev1.Bootstrap{NewWorld: &runtimev1.NewWorld{Seed: "-42", LevelType: "minecraft:flat",
		GeneratorSettings: `{"layers":[]}`, GenerateStructures: new(false)}}
	srv := runtimev1.ServerConfig{Bootstrap: nw}
	existing := func() *props.Properties { return props.Parse([]byte("level-seed=old\nlevel-type=minecraft:normal\n")) }

	res := render(existing(), PropertiesInput{Server: srv, WorldExists: false})
	for k, v := range map[string]string{"level-seed": "-42", "level-type": "minecraft:flat", "generator-settings": `{"layers":[]}`, "generate-structures": "false"} {
		if got := get(t, res.Properties, k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	res = render(existing(), PropertiesInput{Server: srv, WorldExists: true})
	if v := get(t, res.Properties, "level-seed"); v != "old" {
		t.Errorf("level-seed changed with an existing world: %q", v)
	}
	if _, ok := res.Properties.Get("generate-structures"); ok {
		t.Error("generate-structures set with an existing world")
	}
	// Empty newWorld fields go back to the game default.
	res = render(existing(), PropertiesInput{Server: runtimev1.ServerConfig{Bootstrap: &runtimev1.Bootstrap{NewWorld: &runtimev1.NewWorld{}}}})
	if _, ok := res.Properties.Get("level-seed"); ok {
		t.Error("level-seed kept for a random seed")
	}
}

// A pack's settings count for a new world only, and the configuration wins.
func TestPackSettings(t *testing.T) {
	d := openDir(t, t.TempDir())
	exists := false
	start := func(in PropertiesInput, levelType, flight string) {
		t.Helper()
		in.WorldExists, in.Version = exists, "1.7.10"
		res, err := WriteServerProperties(d, in)
		if err != nil {
			t.Fatal(err)
		}
		for k, want := range map[string]string{"level-type": levelType, "allow-flight": flight} {
			if got, _ := res.Properties.Get(k); got != want {
				t.Errorf("%s = %q, want %q", k, got, want)
			}
		}
	}
	pack := func(srv runtimev1.ServerConfig) PropertiesInput {
		return PropertiesInput{Server: srv, PackLevelType: "rwg2_continents", PackAllowFlight: new(true)}
	}
	flight := func(v string) runtimev1.ServerConfig {
		return runtimev1.ServerConfig{Properties: []runtimev1.Property{{Name: "allow-flight", Value: v}}}
	}
	world := func(levelType string) runtimev1.ServerConfig {
		return runtimev1.ServerConfig{Bootstrap: &runtimev1.Bootstrap{NewWorld: &runtimev1.NewWorld{LevelType: levelType}}}
	}
	start(pack(runtimev1.ServerConfig{}), "rwg2_continents", "true")
	start(pack(world("")), "rwg2_continents", "true")
	start(pack(world("minecraft:normal")), "DEFAULT", "true")
	start(pack(flight("false")), "rwg2_continents", "false")
	start(pack(runtimev1.ServerConfig{}), "rwg2_continents", "true")
	// Another pack, or none, starts over while there is no world.
	start(PropertiesInput{}, "", "")
	start(pack(runtimev1.ServerConfig{}), "rwg2_continents", "true")

	exists = true
	start(PropertiesInput{PackLevelType: "other", PackAllowFlight: new(false)}, "rwg2_continents", "true")
	// Neither does the new world's own configuration, which stays set.
	start(PropertiesInput{Server: world("")}, "rwg2_continents", "true")
	// Without the user's choice, the world's own setting is back.
	start(PropertiesInput{Server: flight("false")}, "rwg2_continents", "false")
	start(PropertiesInput{}, "rwg2_continents", "true")
}

// An in-game /whitelist off stands until the access file's generation
// changes; enforce-whitelist has no in-game command and follows the spec.
func TestInGameAllowlistFlagStandsForTheSameGeneration(t *testing.T) {
	dir := t.TempDir()
	acc := func(gen int64) *runtimev1.Access {
		return &runtimev1.Access{Generation: gen, Allowlist: &runtimev1.Allowlist{Enabled: true, Enforce: true}}
	}
	if _, err := (&access.Manager{Dir: openDir(t, dir)}).Prepare(t.Context(), acc(3)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "server.properties")
	for _, tc := range []struct {
		access       *runtimev1.Access
		inGame, want string
	}{
		{acc(3), "false", "false"},
		{acc(3), "true", "true"},
		{acc(3), "maybe", "true"}, // not a boolean: the spec's
		{acc(4), "false", "true"},
		{acc(0), "false", "true"},
	} {
		write(t, path, "white-list="+tc.inGame+"\nenforce-whitelist=false\n")
		if _, err := WriteServerProperties(openDir(t, dir), PropertiesInput{Access: tc.access}); err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(path)
		p := props.Parse(data)
		if v, _ := p.Get("white-list"); v != tc.want {
			t.Errorf("generation %d, in game %s: white-list = %s, want %s", tc.access.Generation, tc.inGame, v, tc.want)
		}
		if v, _ := p.Get("enforce-whitelist"); v != "true" {
			t.Errorf("generation %d: enforce-whitelist = %s", tc.access.Generation, v)
		}
	}
}

func TestPreviouslyManagedKeysAreRemoved(t *testing.T) {
	dir := t.TempDir()
	in := PropertiesInput{Server: runtimev1.ServerConfig{
		Game:       runtimev1.Game{MOTD: "first", Difficulty: new("Easy")},
		Properties: []runtimev1.Property{{Name: "spawn-protection", Value: "0"}, {Name: "pvp", Value: "false"}},
	}}
	if _, err := WriteServerProperties(openDir(t, dir), in); err != nil {
		t.Fatal(err)
	}
	// Someone adds a key through the file manager.
	path := filepath.Join(dir, "server.properties")
	data, _ := os.ReadFile(path)
	write(t, path, string(data)+"view-distance=6\n")

	in.Server.Game = runtimev1.Game{}
	in.Server.Properties = []runtimev1.Property{{Name: "pvp", Value: "true"}}
	if _, err := WriteServerProperties(openDir(t, dir), in); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	p := props.Parse(data)
	for _, k := range []string{"motd", "difficulty", "spawn-protection"} {
		if _, ok := p.Get(k); ok {
			t.Errorf("%s should be removed once no longer managed", k)
		}
	}
	if v, _ := p.Get("pvp"); v != "true" {
		t.Errorf("pvp = %q", v)
	}
	if v, _ := p.Get("view-distance"); v != "6" {
		t.Errorf("user key lost: %q", v)
	}
}

func TestSetYAMLMerges(t *testing.T) {
	const message = "Welcome back to the server. Remember to check the community notice board before joining a world."
	in := []byte(`# This is the global configuration file for Paper.
_version: 29
message: ` + message + `
block-updates:
  disable-noteblock-updates: false
proxies:
  bungee-cord:
    online-mode: true
  proxy-protocol: false # set by the runtime
  velocity:
    enabled: false
    secret: ''
unsupported-settings:
  allow-headless-pistons: false
`)
	out, err := setYAML(in, []yamlValue{yamlScalar("proxies.proxy-protocol", "true")})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{"# This is the global configuration file for Paper.", "_version: 29",
		"proxy-protocol: true # set by the runtime", "bungee-cord:\n    online-mode: true", "secret: ''", "allow-headless-pistons: false",
		"disable-noteblock-updates: false", "message: " + message} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	if strings.Count(s, "proxy-protocol") != 1 {
		t.Errorf("duplicate key:\n%s", s)
	}
	// Order is kept.
	if strings.Index(s, "block-updates") > strings.Index(s, "proxies") || strings.Index(s, "proxies") > strings.Index(s, "unsupported-settings") {
		t.Errorf("order changed:\n%s", s)
	}
}

func TestSetYAMLCreates(t *testing.T) {
	for _, in := range []string{"~\n", "proxies: 5\n"} {
		out, err := setYAML([]byte(in), []yamlValue{yamlScalar("proxies.proxy-protocol", "false")})
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if !strings.Contains(string(out), "proxies:\n  proxy-protocol: false") {
			t.Errorf("%q: got %q", in, out)
		}
	}
	if _, err := setYAML([]byte("- a\n- b\n"), []yamlValue{yamlScalar("proxies.proxy-protocol", "true")}); err == nil {
		t.Error("a list at the top level must fail")
	}
	if _, err := setYAML([]byte("a: [\n"), []yamlValue{yamlScalar("x", "true")}); err == nil {
		t.Error("invalid YAML must fail")
	}
}

// An edit keeps everything else in the file, or fails. A file that already
// has the value is never refused or rewritten.
func TestSetYAMLKeepsContent(t *testing.T) {
	for _, c := range []struct{ name, key, in, want string }{ // no want: refused
		{"last entry wins", "a", "a: 1\nb: 2\na: 3\n", "a: 1\nb: 2\na: 5\n"},
		{"only comments", "a", "# keep me\n\n  # two", "# keep me\n\n  # two\na: 5\n"},
		{"null with comments", "a", "# one\n---\n~ # two\n# three\n", "# one\n# two\n# three\na: 5\n"},
		{"second document", "a", "a: 1\n---\nb: 2\n", ""},
		{"broken second document", "a", "a: 1\n---\nb: [\n", ""},
		{"comment in an empty second document", "a", "a: 1\n---\n~ # two\n", ""},
		{"empty second document", "a", "a: 1\n---\n", "a: 5\n"},
		{"second document, value set", "a", "a:   5\n---\nb: 2\n", "a:   5\n---\nb: 2\n"},
		{"anchor in use", "a", "a: &x 1\nb: *x\n", ""},
		{"anchor in use below", "a", "a: {k: &x 1}\nb: *x\n", ""},
		{"anchor defined twice", "a", "z: &x 0\na: &x 1\nb: *x\n", ""},
		{"anchor in use, value set", "a", "a: &x 5\nb:   *x\n", "a: &x 5\nb:   *x\n"},
		{"anchor not in use", "a", "a: &x 1\n", "a: 5\n"},
		{"alias", "b", "a: &x 1\nb: *x\n", "a: &x 1\nb: 5\n"},
		{"in a shared mapping", "a.k", "a: &x {k: 1}\nb: *x\n", ""},
		{"in a merged mapping", "a.k", "a: &x {k: 1}\nb: {<<: *x}\n", ""},
		{"in a merged mapping, overridden", "a.k", "a: &x {k: 1}\nb: {<<: *x, k: 2}\n", "a: &x {k: 5}\nb: {<<: *x, k: 2}\n"},
		{"through an alias", "b.k", "a: &x {k: 1, z: 2}\nb: *x\n", ""},
		{"through an alias, value set", "b.k", "a: &x {k: 5, z: 2}\nb: *x\n", "a: &x {k: 5, z: 2}\nb: *x\n"},
		{"over a merged value", "b.k", "a: &x {k: 1, z: 2}\nb: {<<: *x}\n", "a: &x {k: 1, z: 2}\nb: {<<: *x, k: 5}\n"},
		{"inside a merged value", "b.k.l", "a: &x {k: {l: 1, z: 2}}\nb: {<<: *x}\n", ""},
		{"alias to its own mapping", "a", "a: 1\nb: &x {c: *x}\n", "a: 5\nb: &x {c: *x}\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, err := setYAML([]byte(c.in), []yamlValue{yamlScalar(c.key, "5")})
			if (err != nil) != (c.want == "") || string(out) != c.want {
				t.Errorf("got %q, %v, want %q", out, err, c.want)
			}
		})
	}
}

func TestConfigurePaperFiles(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigurePaper(openDir(t, dir), "1.21.4", true); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, paperGlobalConfig))
	if err != nil || !strings.Contains(string(data), "proxy-protocol: true") {
		t.Fatalf("paper-global.yml: %q %v", data, err)
	}
	if err := ConfigurePaper(openDir(t, dir), "1.21.4", false); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(filepath.Join(dir, paperGlobalConfig))
	if !strings.Contains(string(data), "proxy-protocol: false") {
		t.Fatalf("not switched off: %q", data)
	}

	// Legacy paper.yml only: set it there so Paper's migration carries it.
	legacy := t.TempDir()
	write(t, filepath.Join(legacy, "paper.yml"), "config-version: 20\nsettings:\n  velocity-support:\n    enabled: false\n")
	if err := ConfigurePaper(openDir(t, legacy), "1.21.4", true); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(filepath.Join(legacy, "paper.yml"))
	if !strings.Contains(string(data), "settings:\n  velocity-support:\n    enabled: false\n  proxy-protocol: true") {
		t.Errorf("paper.yml: %s", data)
	}
	if _, err := os.Stat(filepath.Join(legacy, paperGlobalConfig)); err == nil {
		t.Error("paper-global.yml must not be created next to a legacy paper.yml")
	}

	// QuantumLeaper exits successfully without opening a game port if
	// its initial config is missing. It must not move a verified build.
	leaf := openDir(t, dir)
	if err := ConfigureLeaf(leaf); err != nil {
		t.Fatal(err)
	}
	const loader = "config/leaf-loader.yml"
	if b, err := leaf.Root().ReadFile(loader); err != nil || !strings.Contains(string(b), "enabled: false") {
		t.Fatalf("missing Leaf bootstrap config: %q, %v", b, err)
	}
	if err := leaf.WriteFile(loader, []byte("download-retries: 5\nauto-update:\n  enabled: true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := ConfigureLeaf(leaf); err != nil {
		t.Fatal(err)
	}
	if b, err := leaf.Root().ReadFile(loader); err != nil || !strings.Contains(string(b), "enabled: false") || !strings.Contains(string(b), "download-retries: 5") {
		t.Fatalf("Leaf loader config %q, %v", b, err)
	}

	// A folder linking out of the volume fails the write.
	outside, linked := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(linked, "config")); err != nil {
		t.Fatal(err)
	}
	if err := ConfigurePaper(openDir(t, linked), "1.21.4", true); err == nil {
		t.Error("wrote through a link out of the data directory")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("written outside the data directory: %v", entries)
	}
}

// Paper reads paper.yml before 1.19 and config/paper-global.yml since. A
// first start has neither, and a volume that an earlier agent prepared for
// 1.18 has both.
func TestConfigurePaperVersions(t *testing.T) {
	const forwards = "settings:\n  velocity-support:\n    enabled: true\n  keep: 1\n"
	const global = "proxies:\n  velocity:\n    enabled: true\n"
	for _, c := range []struct {
		name, version  string
		legacy, global string
		proxy          bool
		// The files afterwards, "" for none.
		wantLegacy, wantGlobal string
	}{
		{"1.18.2 at first", "1.18.2", "", "", true, "settings:\n  proxy-protocol: true\n  velocity-support:\n    enabled: false\n", ""},
		{"1.18.2 with both", "1.18.2", forwards, global, true, "settings:\n  velocity-support:\n    enabled: false\n  keep: 1\n  proxy-protocol: true\n", global},
		{"1.17.1 at first", "1.17.1", "", "", false, "", ""},
		{"1.17.1 forwarding", "1.17.1", forwards, global, false, "settings:\n  velocity-support:\n    enabled: false\n  keep: 1\n  proxy-protocol: false\n", global},
		{"1.19 at first", "1.19", "", "", true, "", "proxies:\n  proxy-protocol: true\n  velocity:\n    enabled: false\n"},
		{"1.19 after 1.18", "1.19.4", forwards, "", true, "settings:\n  velocity-support:\n    enabled: false\n  keep: 1\n  proxy-protocol: true\n", ""},
		{"26.3 with both", "26.3", forwards, global, true, "settings:\n  velocity-support:\n    enabled: false\n  keep: 1\n  proxy-protocol: true\n",
			"proxies:\n  velocity:\n    enabled: false\n  proxy-protocol: true\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, data := range map[string]string{legacyPaperConfig: c.legacy, paperGlobalConfig: c.global} {
				if data != "" {
					write(t, filepath.Join(dir, name), data)
				}
			}
			if err := ConfigurePaper(openDir(t, dir), c.version, c.proxy); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]string{legacyPaperConfig: c.wantLegacy, paperGlobalConfig: c.wantGlobal} {
				if data, _ := os.ReadFile(filepath.Join(dir, name)); string(data) != want {
					t.Errorf("%s: got %q, want %q", name, data, want)
				}
			}
		})
	}
}

func TestConfigurePaperDisablesForwarding(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, paperGlobalConfig), "proxies:\n  velocity:\n    enabled: true\n    online-mode: true\n    secret: abc\n")
	write(t, filepath.Join(dir, "spigot.yml"), "settings:\n  bungeecord: true\n  debug: false\n")
	if err := ConfigurePaper(openDir(t, dir), "1.21.4", false); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, paperGlobalConfig))
	if !strings.Contains(string(data), "velocity:\n    enabled: false\n    online-mode: true\n    secret: abc") {
		t.Errorf("paper-global.yml: %s", data)
	}
	data, _ = os.ReadFile(filepath.Join(dir, "spigot.yml"))
	if !strings.Contains(string(data), "bungeecord: false") || !strings.Contains(string(data), "debug: false") {
		t.Errorf("spigot.yml: %s", data)
	}
	// No spigot.yml yet: none is created (its default is already false).
	dir2 := t.TempDir()
	if err := ConfigurePaper(openDir(t, dir2), "1.21.4", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir2, "spigot.yml")); err == nil {
		t.Error("spigot.yml created")
	}
}

func openDir(t *testing.T, path string) *datadir.Dir {
	t.Helper()
	d, err := datadir.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// Minecraft 1.8.1 to 1.11.2 can't read from a connection on amd64 with their
// native transport and a newer Java than 8, so nobody could join.
func TestNativeTransport(t *testing.T) {
	const key = "use-native-transport"
	for _, c := range []struct {
		version string
		java    int
		want    string // "" leaves it to the game
	}{
		{"1.7.10", 11, ""},
		{"1.8", 17, ""},
		{"1.8.1", 17, "false"},
		{"1.8.8", 11, "false"},
		{"1.8.9", 8, ""}, // Forge
		{"1.9", 17, "false"},
		{"1.11.2", 11, "false"},
		{"1.12", 17, ""},
		{"1.21.4", 21, ""},
		{"26.4", 25, ""},
	} {
		res := render(nil, PropertiesInput{Version: c.version, JavaMajor: c.java})
		if got, _ := res.Properties.Get(key); got != c.want {
			t.Errorf("%s on Java %d: %q, want %q", c.version, c.java, got, c.want)
		}
	}

	// The owner's own value wins. Without one, the game's default is back once
	// an upgrade brings a version that works.
	owner := runtimev1.ServerConfig{Properties: []runtimev1.Property{{Name: key, Value: "true"}}}
	for _, c := range []struct {
		server       runtimev1.ServerConfig
		before, want string
	}{{owner, "true", "true"}, {runtimev1.ServerConfig{}, "false", ""}} {
		old := render(nil, PropertiesInput{Version: "1.11.2", JavaMajor: 11, Server: c.server})
		if got, _ := old.Properties.Get(key); got != c.before {
			t.Errorf("with the owner's %+v it is %q", c.server.Properties, got)
		}
		upgraded := render(old.Properties, PropertiesInput{Version: "1.12.2", JavaMajor: 11, Server: c.server, previouslyManaged: old.Managed})
		if got, _ := upgraded.Properties.Get(key); got != c.want {
			t.Errorf("after the upgrade: %q, want %q", got, c.want)
		}
	}
}
