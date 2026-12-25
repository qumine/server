package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

func voiceChat(port string) runtimev1.ConfigFile {
	return runtimev1.ConfigFile{Path: "config/voicechat/voicechat-server.properties", Format: runtimev1.ConfigFormatProperties,
		Set: []runtimev1.ConfigKey{{Key: "port", Value: port}, {Key: "bind_address", Value: "*"}}}
}

// Configs are set at every start, after the modpack and addons; a
// modpack's override is the customer's file, so a config may set it.
func TestPrepareSetsConfigs(t *testing.T) {
	m := newModdedServer(t)
	pack := m.host.pack(t, map[string][]byte{"mods/packmod.jar": fabricJar(t, "packmod")},
		map[string][]byte{"config/voicechat/voicechat-server.properties": []byte("# Simple Voice Chat\nport=24454\nmax_voice_distance=48.0\n")})
	addon := m.host.addon("voicechat", fabricJar(t, "voicechat"))
	webserver := runtimev1.ConfigFile{Path: "config/bluemap/webserver.conf", Format: runtimev1.ConfigFormatHOCON,
		Set: []runtimev1.ConfigKey{{Key: "port", Value: "30002"}}}
	m.configs = []runtimev1.ConfigFile{voiceChat("30001"), webserver}
	m.mustPrepare(pack, addon)
	if got, want := m.read("config/voicechat/voicechat-server.properties"), "# Simple Voice Chat\nport=30001\nmax_voice_distance=48.0\nbind_address=*\n"; got != want {
		t.Errorf("voice chat config = %q, want %q", got, want)
	}
	if got := m.read("config/bluemap/webserver.conf"); got != "port: 30002\n" {
		t.Errorf("webserver.conf = %q", got)
	}
	// The next start sets them again, over a change made in between.
	if err := os.WriteFile(filepath.Join(m.dir, "config/voicechat/voicechat-server.properties"), []byte("port=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.configs = []runtimev1.ConfigFile{voiceChat("30003")}
	m.mustPrepare(pack, addon)
	if got := m.read("config/voicechat/voicechat-server.properties"); got != "port=30003\nbind_address=*\n" {
		t.Errorf("voice chat config = %q", got)
	}
}

func TestPrepareConfigFailed(t *testing.T) {
	m := newModdedServer(t)
	pack := m.host.pack(t, map[string][]byte{"config/voicechat/voicechat-server.properties": []byte("port=24454\n")}, nil)
	m.configs = []runtimev1.ConfigFile{voiceChat("30001")}
	reason, err := m.prepare(pack, m.host.addon("voicechat", fabricJar(t, "voicechat")))
	if reason != agentv1.ReasonConfigFailed || !strings.Contains(err.Error(), "config/voicechat/voicechat-server.properties: ") {
		t.Fatalf("reason %q, err = %v, want ConfigFailed naming the path", reason, err)
	}
	if got := m.read("config/voicechat/voicechat-server.properties"); got != "port=24454\n" {
		t.Errorf("the modpack's file changed: %q", got)
	}
}
