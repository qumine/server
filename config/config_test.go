package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// operatorConfig is shaped like the ConfigMap the operator renders
// (resolve.Applied), including its pod settings, which the runtime ignores.
var operatorConfig = `{
  "runtime": {"type": "Paper", "version": "26.3", "image": "registry/qumine-server@sha256:` + "0000000000000000000000000000000000000000000000000000000000000000" + `", "dataVersion": 5023},
  "server": {
    "eulaAccepted": true,
    "software": {"type": "Paper", "version": "26.3"},
    "game": {"motd": "Hi\nthere", "maxPlayers": 20, "difficulty": "Normal"},
    "properties": [{"name": "spawn-protection", "value": "0"}],
    "addons": [{"name": "LuckPerms", "kind": "Plugin", "url": "https://cdn.modrinth.com/x.jar", "checksum": "sha512:` + strings.Repeat("ab", 64) + `"}],
    "jvm": {"garbageCollector": "ZGC", "heapPercentage": 75, "systemProperties": [{"name": "paper.playerconnection.keepalive", "value": "60"}]},
    "timeZone": "Europe/Berlin",
    "proxyProtocol": "V2",
    "bootstrap": {"newWorld": {"seed": "42"}},
    "someFutureField": true
  },
  "pod": {"memory": "4Gi", "cpu": "1", "ephemeralStorage": "2Gi", "stopGracePeriodSeconds": 120, "startupTimeoutSeconds": 600}
}`

func TestValidateConfig(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ name, old, new, want string }{
		{"bad checksum", `"sha512:` + strings.Repeat("ab", 64) + `"`, `"sha512:aa"`, "invalid checksum"},
		{"http addon", `"https://cdn.modrinth.com/x.jar"`, `"http://cdn.modrinth.com/x.jar"`, "url must be https"},
		{"unknown software", `"software": {"type": "Paper"`, `"software": {"type": "Spigot"`, `type "Spigot" is not supported`},
		{"proxy on vanilla", `"software": {"type": "Paper"`, `"software": {"type": "Vanilla"`, "proxyProtocol V2 needs Paper"},
		{"control chars", `"value": "0"`, `"value": "0\u0000"`, "contains control characters"},
		// The operator sends defaulted fields as effective values.
		{"no maxPlayers", `"maxPlayers": 20, `, ``, "maxPlayers 0 is not positive"},
		// The CRD's range.
		{"heapPercentage below 25", `"heapPercentage": 75`, `"heapPercentage": 24`, "heapPercentage 24 is out of range"},
		{"heapPercentage above 90", `"heapPercentage": 75`, `"heapPercentage": 91`, "heapPercentage 91 is out of range"},
		{"no garbageCollector", `"garbageCollector": "ZGC", `, ``, `garbageCollector "" is unknown`},
		{"no timeZone", `"timeZone": "Europe/Berlin",`, ``, `timeZone "" is invalid`},
		{"no proxyProtocol", `"proxyProtocol": "V2",`, ``, `proxyProtocol "" is unknown`},
	} {
		cfg := strings.Replace(operatorConfig, c.old, c.new, 1)
		if cfg == operatorConfig {
			t.Fatalf("%s: %s not in the base config", c.name, c.old)
		}
		path := filepath.Join(dir, c.name+".json")
		if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}

func TestAccess(t *testing.T) {
	for _, c := range []struct {
		access string
		ok     bool
	}{
		{`{"operators":[{"xuid":"2535400000000001","name":"Good Player"}],"allowlist":{"enabled":true,"players":[{"name":"Ærø#1234"}]}}`, true},
		{`{"operators":[{"name":"Good Player"}]}`, false},
		{`{"operators":[{"xuid":"25354\" x","name":"Good Player"}]}`, false},
		{`{"allowlist":{"enabled":true,"players":[{"name":"x\" y"}]}}`, false},
		{`{"allowlist":{"enabled":true,"players":[{"xuid":"2535400000000001"}]}}`, false},
	} {
		if _, err := ParseAccess([]byte(`{"bedrock":` + c.access + `}`)); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.access, err)
		}
	}
	if _, err := ParseAccess([]byte(`{"operators":[{"uuid":"nope","name":"x","level":4}]}`)); err == nil {
		t.Error("invalid uuid accepted")
	}
	if _, err := ParseAccess([]byte(`{"operators":[{"uuid":"069a79f4-44e9-4726-a5be-fca90e38aaf5","name":"Notch"}]}`)); err == nil {
		t.Error("an operator without a level accepted")
	}
	// The CRD's PlayerName: at most 16 characters, Floodgate's "." included.
	for name, valid := range map[string]bool{
		"." + strings.Repeat("a", 15): true,
		"." + strings.Repeat("a", 16): false,
	} {
		_, err := ParseAccess([]byte(`{"allowlist":{"players":[{"name":"` + name + `"}]}}`))
		if (err == nil) != valid {
			t.Errorf("player name %q: err = %v", name, err)
		}
	}
	if a, err := ParseAccess(nil); err != nil || a == nil {
		t.Error("an empty access file must be valid")
	}
	if a, _, err := LoadAccess(filepath.Join(t.TempDir(), "missing")); err != nil || a == nil {
		t.Error("a missing access file means no entries")
	}
}

func TestValidateConfigLoaders(t *testing.T) {
	dir := t.TempDir()
	modAddon := `"kind": "Plugin"`
	for _, c := range []struct{ name, software, kind, want string }{
		{"fabric with a mod", "Fabric", `"kind": "Mod"`, ""},
		{"neoforge with a mod", "NeoForge", `"kind": "Mod"`, ""},
		{"fabric with a datapack", "Fabric", `"kind": "Datapack"`, ""},
		{"mod on paper", "Paper", `"kind": "Mod"`, `addon "LuckPerms": mods need Fabric, Quilt, Forge or NeoForge`},
		{"plugin on fabric", "Fabric", `"kind": "Plugin"`, "plugins need Paper, Purpur, Leaf or Folia"},
		{"forge with a mod", "Forge", `"kind": "Mod"`, ""},
		{"lwjgl3ify on another game", `Forge", "loaderVersion": "10.13.4.1614+lwjgl3ify.3.1.0`, `"kind": "Mod"`, "lwjgl3ify needs Forge for Minecraft 1.7.10"},
	} {
		cfg := strings.Replace(operatorConfig, `"proxyProtocol": "V2"`, `"proxyProtocol": "None"`, 1)
		cfg = strings.Replace(cfg, `"software": {"type": "Paper"`, `"software": {"type": "`+c.software+`"`, 1)
		cfg = strings.Replace(cfg, modAddon, c.kind, 1)
		path := filepath.Join(dir, c.name+".json")
		if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadConfig(path)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}

func TestValidateConfigModpack(t *testing.T) {
	dir := t.TempDir()
	modpack := `"modpack": {"url": "https://cdn.modrinth.com/pack.mrpack", "checksum": "sha512:` + strings.Repeat("cd", 64) + `", "exclude": ["mods/x-*.jar"]},`
	for _, c := range []struct{ name, software, old, new, want string }{
		{"fabric", "Fabric", "", "", ""},
		{"sha256", "Fabric", `"sha512:` + strings.Repeat("cd", 64) + `"`, `"sha256:` + strings.Repeat("cd", 32) + `"`, ""},
		{"paper", "Paper", "", "", "server.modpack needs Fabric, Quilt, Forge or NeoForge, not Paper"},
		{"http", "Fabric", `"https://cdn.modrinth.com/pack.mrpack"`, `"http://cdn.modrinth.com/pack.mrpack"`, "server.modpack.url must be https"},
		{"bad checksum", "Fabric", `"sha512:` + strings.Repeat("cd", 64) + `"`, `"sha512:cd"`, "server.modpack.checksum is invalid"},
	} {
		cfg := strings.Replace(operatorConfig, `"proxyProtocol": "V2"`, `"proxyProtocol": "None"`, 1)
		cfg = strings.Replace(cfg, `"software": {"type": "Paper"`, `"software": {"type": "`+c.software+`"`, 1)
		cfg = strings.Replace(cfg, `"addons": [`, modpack+"\n    \"addons\": [", 1)
		cfg = strings.Replace(cfg, `"kind": "Plugin"`, `"kind": "Datapack"`, 1)
		if c.old != "" {
			cfg = strings.Replace(cfg, c.old, c.new, 1)
		}
		path := filepath.Join(dir, c.name+".json")
		if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadConfig(path)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}
