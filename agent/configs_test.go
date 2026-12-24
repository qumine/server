package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/dist"

	"github.com/qumine/server/config"
	"github.com/qumine/server/fetch"
)

// prepareConfigs runs prepare for a Fabric 1.21.1 server with the pack,
// one addon and configs, returning the failure's reason, or "".
func (m *moddedServer) prepareConfigs(pack *runtimev1.Modpack, addon runtimev1.Addon, configs ...runtimev1.ConfigFile) (string, error) {
	m.t.Helper()
	opts := Options{Downloader: fetch.Downloader{Client: m.host.srv.Client()}, Resolver: accounts{}}
	opts.defaults()
	cfg := &runtimev1.Config{Server: runtimev1.ServerConfig{
		EULAAccepted: true,
		Software:     runtimev1.Software{Type: runtimev1.SoftwareFabric, Version: "1.21.1"},
		Game:         runtimev1.Game{MaxPlayers: 5},
		Addons:       []runtimev1.Addon{addon},
		Modpack:      pack,
		JVM:          runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorG1, HeapPercentage: 75},
		TimeZone:     "UTC", ProxyProtocol: runtimev1.ProxyProtocolNone,
		Configs: configs,
	}}
	ri := &config.RuntimeInfo{Type: runtimev1.SoftwareFabric, Version: "1.21.1", LoaderVersion: "0.16.10", ServerJar: "/opt/qumine/server.jar"}
	m.d.Freeze()
	opts.observe = func(dist.Progress) {}
	_, err := prepare(m.t.Context(), opts, cfg, &runtimev1.Access{}, ri, m.d)
	if err == nil {
		return "", nil
	}
	f, ok := errors.AsType[*failure](err)
	if !ok {
		m.t.Fatalf("prepare: %v is not a failure", err)
	}
	return f.reason, err
}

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
	if _, err := m.prepareConfigs(pack, addon, voiceChat("30001"), webserver); err != nil {
		t.Fatal(err)
	}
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
	if _, err := m.prepareConfigs(pack, addon, voiceChat("30003")); err != nil {
		t.Fatal(err)
	}
	if got := m.read("config/voicechat/voicechat-server.properties"); got != "port=30003\nbind_address=*\n" {
		t.Errorf("voice chat config = %q", got)
	}
}

func TestPrepareConfigFailed(t *testing.T) {
	t.Run("a file of the modpack's index", func(t *testing.T) {
		m := newModdedServer(t)
		pack := m.host.pack(t, map[string][]byte{"config/voicechat/voicechat-server.properties": []byte("port=24454\n")}, nil)
		reason, err := m.prepareConfigs(pack, m.host.addon("voicechat", fabricJar(t, "voicechat")), voiceChat("30001"))
		if reason != agentv1.ReasonConfigFailed || !strings.Contains(err.Error(), "config/voicechat/voicechat-server.properties: ") {
			t.Fatalf("reason %q, err = %v, want ConfigFailed naming the path", reason, err)
		}
		if got := m.read("config/voicechat/voicechat-server.properties"); got != "port=24454\n" {
			t.Errorf("the modpack's file changed: %q", got)
		}
	})
	t.Run("a symbolic link", func(t *testing.T) {
		m := newModdedServer(t)
		if err := os.MkdirAll(filepath.Join(m.dir, "world"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(m.dir, "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../world", filepath.Join(m.dir, "config/voicechat")); err != nil {
			t.Fatal(err)
		}
		reason, err := m.prepareConfigs(nil, m.host.addon("voicechat", fabricJar(t, "voicechat")), voiceChat("30001"))
		if reason != agentv1.ReasonConfigFailed || !strings.Contains(err.Error(), "config/voicechat is a symbolic link") {
			t.Fatalf("reason %q, err = %v, want ConfigFailed for the link", reason, err)
		}
		if got := m.read("world/voicechat-server.properties"); got != "<missing>" {
			t.Errorf("written through the link: %q", got)
		}
	})
}
