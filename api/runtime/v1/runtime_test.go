package v1

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestWire pins the bytes of the config and access files. Digest-pinned
// runtime images keep running across operator upgrades, so every operator
// must write what they read.
func TestWire(t *testing.T) {
	for _, tc := range []struct {
		file  string
		value any
	}{
		{"config-full.json", Config{
			Runtime: Runtime{Type: SoftwarePaper, Version: "1.21.4",
				Image: "ghcr.io/qumine/runtime@sha256:" + strings.Repeat("1", 64), DataVersion: 4189},
			Server: ServerConfig{
				EULAAccepted: true,
				Software:     Software{Type: SoftwarePaper, Version: "1.21.4"},
				Game: Game{MOTD: "Survival\nWelcome", MaxPlayers: 50, Difficulty: new("Hard"),
					GameMode: new("Adventure"), Hardcore: new(true)},
				Properties: []Property{{Name: "view-distance", Value: "12"}, {Name: "pvp", Value: "false"}},
				Addons: []Addon{
					{Name: "luckperms", Kind: AddonPlugin, URL: "https://example.com/luckperms.jar",
						Checksum: "sha256:" + strings.Repeat("a", 64)},
					{Name: "terralith", Kind: AddonDatapack, URL: "https://example.com/terralith.zip",
						Checksum: "sha512:" + strings.Repeat("b", 128)},
				},
				JVM: JVM{GarbageCollector: GarbageCollectorZGC, HeapPercentage: 80,
					SystemProperties: []SystemProperty{{Name: "paper.playerconnection.keepalive", Value: "60"}}},
				TimeZone:      "Europe/Berlin",
				ProxyProtocol: ProxyProtocolV2,
				Bootstrap: &Bootstrap{NewWorld: &NewWorld{Seed: "-4172144997902289642",
					LevelType: "minecraft:flat", GeneratorSettings: `{"layers":[]}`, GenerateStructures: new(false)}},
				Ports: []Port{
					{Name: "voice", Protocol: PortProtocolUDP, Port: 30001},
					{Name: "map", Protocol: PortProtocolTCP, Port: 30002, AppProtocol: "http"},
				},
				Configs: []ConfigFile{
					{Path: "plugins/voicechat/voicechat-server.properties", Format: ConfigFormatProperties,
						Set: []ConfigKey{{Key: "port", Value: "30001"}, {Key: "voice_host", Value: "acme.example.com:30001"}}},
					{Path: "plugins/Geyser-Spigot/config.yml", Format: ConfigFormatYAML,
						Set: []ConfigKey{{Key: "remote.auth-type", Value: "floodgate"}}},
					{Path: "plugins/BlueMap/core.conf", Format: ConfigFormatHOCON,
						Set: []ConfigKey{{Key: "accept-download", Value: "true"}}},
				},
			},
		}},
		{"config-minimal.json", Config{
			Runtime: Runtime{Type: SoftwareVanilla, Version: "1.21.4",
				Image: "ghcr.io/qumine/runtime@sha256:" + strings.Repeat("2", 64), DataVersion: 4189},
			Server: ServerConfig{
				EULAAccepted:  true,
				Software:      Software{Type: SoftwareVanilla, Version: "1.21.4"},
				Game:          Game{MaxPlayers: 20},
				JVM:           JVM{GarbageCollector: GarbageCollectorG1, HeapPercentage: 75},
				TimeZone:      "UTC",
				ProxyProtocol: ProxyProtocolNone,
			},
		}},
		{"config-pumpkin.json", Config{
			Runtime: Runtime{Type: SoftwarePumpkin, Version: "26.4",
				Image: "ghcr.io/qumine/runtime@sha256:" + strings.Repeat("4", 64), Build: "0.3.0"},
			Server: ServerConfig{
				EULAAccepted:  true,
				Software:      Software{Type: SoftwarePumpkin, Version: "26.4"},
				Game:          Game{MaxPlayers: 20},
				Properties:    []Property{{Name: "networking.java.view_distance", Value: "10"}},
				Bedrock:       true,
				TimeZone:      "UTC",
				ProxyProtocol: ProxyProtocolV2,
			},
		}},
		{"config-loader.json", Config{
			Runtime: Runtime{Type: SoftwareFabric, Version: "1.21.1",
				Image: "ghcr.io/qumine/runtime@sha256:" + strings.Repeat("3", 64), DataVersion: 3955, LoaderVersion: "0.16.10"},
			Server: ServerConfig{
				EULAAccepted: true,
				Software:     Software{Type: SoftwareFabric, Version: "1.21.1"},
				Game:         Game{MaxPlayers: 20},
				Addons: []Addon{{Name: "fabric-api", Kind: AddonMod, URL: "https://cdn.modrinth.com/fabric-api.jar",
					Checksum: "sha512:" + strings.Repeat("d", 128)}},
				Modpack: &Modpack{URL: "https://cdn.modrinth.com/pack.mrpack", Checksum: "sha512:" + strings.Repeat("e", 128),
					Exclude: []string{"mods/journeymap-*.jar", "config/xaero/*"}},
				JVM:           JVM{GarbageCollector: GarbageCollectorG1, HeapPercentage: 75},
				TimeZone:      "UTC",
				ProxyProtocol: ProxyProtocolNone,
			},
		}},
		{"server-world-policy.json", ServerConfig{
			EULAAccepted:  true,
			WorldPolicy:   WorldPolicyRequireExisting,
			Software:      Software{Type: SoftwareVanilla, Version: "1.21.4"},
			Game:          Game{MaxPlayers: 20},
			JVM:           JVM{GarbageCollector: GarbageCollectorG1, HeapPercentage: 75},
			TimeZone:      "UTC",
			ProxyProtocol: ProxyProtocolNone,
		}},
		{"jvm-adaptive.json", JVM{GarbageCollector: GarbageCollectorG1, HeapPercentage: 75, AdaptiveHeap: true}},
		{"modpack-server-zip.json", Modpack{Format: ModpackServerZip, File: "pack.zip", Checksum: "sha256:" + strings.Repeat("a", 64)}},
		{"bootstrap-new-world.json", Bootstrap{NewWorld: &NewWorld{}}},
		{"bootstrap-archive.json", Bootstrap{Archive: &Archive{
			URL: "https://bucket.example.com/world.tar.zst?X-Amz-Signature=abc", Checksum: "sha256:" + strings.Repeat("c", 64)}}},
		{"access-full.json", Access{
			Operators: []Operator{
				{UUID: "069a79f4-44e9-4726-a5be-fca90e38aaf5", Name: "Notch", Level: 4, BypassesPlayerLimit: true},
				{UUID: "00000000-0000-0000-0009-01f2b3c4d5e6", Name: ".BedrockPlayer", Level: 2},
			},
			Allowlist: &Allowlist{Enabled: true, Enforce: false, Players: []Player{
				{Name: "jeb_", UUID: "853c80ef-3c37-49fd-aa49-938b674adae6"},
				{Name: "Dinnerbone"},
			}},
			Generation: 7,
		}},
		{"access-empty.json", Access{}},
		{"access-bedrock.json", Access{Generation: 7, Bedrock: &BedrockAccess{
			Operators: []BedrockPlayer{{XUID: "2535400000000001", Name: "Good Player"}},
			Allowlist: &BedrockAllowlist{Enabled: true, Players: []BedrockPlayer{{Name: "Ærø#1234"}}},
		}}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			fixture, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			var want bytes.Buffer
			if err := json.Compact(&want, fixture); err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(tc.value)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want.Bytes()) {
				t.Errorf("the encoding changed:\n got %s\nwant %s", got, want.Bytes())
			}
			decoded := reflect.New(reflect.TypeOf(tc.value))
			if err := json.Unmarshal(fixture, decoded.Interface()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded.Elem().Interface(), tc.value) {
				t.Errorf("the decoding changed: %+v", decoded.Elem().Interface())
			}
		})
	}
}

// Paper took a PROXY header in the middle of 1.18.2, Pumpkin in 26.4.
func TestSupportsProxyV2(t *testing.T) {
	for _, c := range []struct {
		software       SoftwareType
		version, build string
		want           bool
	}{
		{SoftwarePaper, "1.8.8", "", false}, {SoftwarePaper, "1.17.1", "", false}, {SoftwarePaper, "1.18", "", false}, {SoftwarePurpur, "1.18.1", "", false},
		{SoftwarePaper, "1.18.2", "", true}, {SoftwarePaper, "1.18.2", "359", false}, {SoftwarePaper, "1.18.2", "360", true},
		{SoftwarePurpur, "1.18.2", "", true}, {SoftwarePurpur, "1.18.2", "1629", false}, {SoftwarePurpur, "1.18.2", "1630", true},
		{SoftwarePaper, "1.19", "1", true}, {SoftwareFolia, "26.3", "", true},
		{SoftwarePumpkin, "26.3", "", false}, {SoftwarePumpkin, "26.4", "", true}, {SoftwareVanilla, "26.3", "", false},
	} {
		if got := (Software{Type: c.software, Version: c.version, Build: c.build}).SupportsProxyV2(); got != c.want {
			t.Errorf("%s %s build %q: %v", c.software, c.version, c.build, got)
		}
	}
}
