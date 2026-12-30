package config

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

// The standalone chart is another writer of the runtime contract.
func TestHelmConfig(t *testing.T) {
	helm := os.Getenv("HELM")
	if helm == "" {
		t.Skip("make chart sets HELM")
	}
	render := func(args ...string) ([]byte, error) {
		return exec.Command(helm, append([]string{"template", "test", "../charts/server", "--kube-version", "1.35.0", "--show-only", "templates/config.yaml"}, args...)...).CombinedOutput()
	}
	load := func(t *testing.T, manifest []byte) *runtimev1.Config {
		t.Helper()
		var cm struct{ Data map[string]string }
		if err := yaml.Unmarshal(manifest, &cm); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		for _, name := range []string{"config.json", "access.json"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(cm.Data[name]), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := LoadAccess(filepath.Join(dir, "access.json")); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(filepath.Join(dir, "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	for _, args := range [][]string{nil, {"--set-string", "eulaAccepted=true"}} {
		if out, err := render(args...); err == nil || !bytes.Contains(out, []byte("set eulaAccepted=true")) {
			t.Fatalf("expected EULA gate for %v: %v: %s", args, err, out)
		}
	}
	t.Run("startup and shutdown windows", func(t *testing.T) {
		args := []string{"template", "test", "../charts/server", "--kube-version", "1.35.0", "--show-only", "templates/statefulset.yaml", "--set", "eulaAccepted=true"}
		out, err := exec.Command(helm, append(args, "--set", "startupProbe.periodSeconds=8,startupProbe.failureThreshold=150,terminationGracePeriodSeconds=300,unresponsiveTimeoutSeconds=600,liveBackupTimeoutSeconds=900")...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if !bytes.Contains(out, []byte("--live-backup-timeout=900s")) {
			t.Fatal("missing live backup timeout")
		}
		if !bytes.Contains(out, []byte("--unresponsive-timeout=600s")) {
			t.Fatal("missing unresponsive timeout")
		}
		var workload struct {
			Spec struct {
				Template struct {
					Spec struct {
						TerminationGracePeriodSeconds int
						Containers                    []struct {
							StartupProbe struct {
								HTTPGet                         struct{ Path, Port string }
								PeriodSeconds, FailureThreshold int
							}
						}
					}
				}
			}
		}
		if err := yaml.Unmarshal(out, &workload); err != nil {
			t.Fatal(err)
		}
		pod := workload.Spec.Template.Spec
		probe := pod.Containers[0].StartupProbe
		if pod.TerminationGracePeriodSeconds != 300 || probe.HTTPGet.Path != "/readyz" || probe.HTTPGet.Port != "agent" || probe.PeriodSeconds != 8 || probe.FailureThreshold != 150 {
			t.Errorf("unexpected shutdown grace or startup probe: %+v", pod)
		}
		for _, bad := range []string{"startupProbe.periodSeconds=0", "startupProbe.failureThreshold=1.5", "terminationGracePeriodSeconds=60", "unresponsiveTimeoutSeconds=-1", "liveBackupTimeoutSeconds=0"} {
			if err := exec.Command(helm, append(args, "--set", bad)...).Run(); err == nil {
				t.Errorf("accepted %s", bad)
			}
		}
	})
	// helm upgrade --reuse-values from v0.1.0 or v0.2.0 lacks these keys. A
	// null removes a key like that.
	t.Run("reused values", func(t *testing.T) {
		args := []string{"template", "test", "../charts/server", "--kube-version", "1.35.0", "--set", "eulaAccepted=true,geyser.enabled=true"}
		want, err := exec.Command(helm, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, want)
		}
		for _, missing := range []string{
			"unresponsiveTimeoutSeconds=null,liveBackupTimeoutSeconds=null,worldPolicy=null,geyser.authType=null,geyser.url=null,geyser.checksum=null",
			"startupProbe=null,terminationGracePeriodSeconds=null,unresponsiveTimeoutSeconds=null,liveBackupTimeoutSeconds=null,worldPolicy=null,configs=null,service.extraPorts=null",
		} {
			if out, err := exec.Command(helm, append(args, "--set", missing)...).CombinedOutput(); err != nil || !bytes.Equal(out, want) {
				t.Errorf("%s changed the defaults: %v\n%s", missing, err, out)
			}
		}
	})
	t.Run("metrics stay off Services", func(t *testing.T) {
		for chart, values := range map[string]string{"server": "eulaAccepted=true", "mirror": "image=local/mirror"} {
			for _, port := range []string{"9091", "0"} {
				out, err := exec.Command(helm, "template", "test", "../charts/"+chart, "--kube-version", "1.35.0", "--set", values+",metrics.port="+port).CombinedOutput()
				if err != nil {
					t.Fatalf("%s: %v: %s", chart, err, out)
				}
				enabled := port != "0"
				if bytes.Contains(out, []byte("containerPort: 9091")) != enabled || bytes.Contains(out, []byte("--metrics-bind-address=:9091")) != enabled {
					t.Errorf("%s: metrics listener and named port disagree for %s", chart, port)
				}
				for doc := range strings.SplitSeq(string(out), "\n---") {
					if strings.Contains(doc, "kind: Service\n") && (strings.Contains(doc, "9091") || strings.Contains(doc, "metrics")) {
						t.Errorf("%s exposed metrics through a Service", chart)
					}
				}
			}
		}
	})
	t.Run("plugin ports", func(t *testing.T) {
		opts := "eulaAccepted=true," +
			"service.extraPorts[0].name=voice,service.extraPorts[0].port=24454,service.extraPorts[0].protocol=UDP," +
			"service.extraPorts[1].name=map,service.extraPorts[1].port=8123,service.extraPorts[1].protocol=TCP"
		out, err := exec.Command(helm, "template", "test", "../charts/server", "--kube-version", "1.35.0", "--set", opts).CombinedOutput()
		if err != nil {
			t.Fatal(err, string(out))
		}
		for _, want := range []string{
			`name: "voice", containerPort: 24454, protocol: UDP`,
			`port: 24454, targetPort: "voice", protocol: UDP`,
			`name: "map", containerPort: 8123, protocol: TCP`,
			`port: 8123, targetPort: "map", protocol: TCP`,
		} {
			if bytes.Count(out, []byte(want)) != 1 {
				t.Errorf("expected exactly one %s", want)
			}
		}
		for _, bad := range []string{
			"metrics.port=8123",
			"service.port=8123",
			"service.extraPorts[1].port=8080",
			"service.extraPorts[1].port=24455",
			"service.extraPorts[1].name=agent",
			"service.extraPorts[1].name=voice",
			"service.extraPorts[1].protocol=SCTP",
			"service.extraPorts[1].port=24454,service.extraPorts[1].protocol=UDP",
		} {
			if _, err := render("--set", opts+","+bad); err == nil {
				t.Errorf("accepted %s", bad)
			}
		}
	})
	t.Run("Geyser Standalone", func(t *testing.T) {
		args := []string{"template", "test", "../charts/server", "--kube-version", "1.35.0", "--set", "eulaAccepted=true,geyser.enabled=true,software=Vanilla", "--set-string", "version=26.3"}
		out, err := exec.Command(helm, args...).CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte(`args: ["geyser"]`)) || !bytes.Contains(out, []byte(`GEYSER_JAVA_AUTH_TYPE, value: "online"`)) || bytes.Count(out, []byte("targetPort: bedrock-rtc")) != 2 {
			t.Fatalf("invalid Vanilla bridge: %v\n%s", err, out)
		}
		const src = "https://download.geysermc.org/v2/projects/geyser/versions/2.12.2/builds/1344/downloads/standalone"
		sum := "sha256:" + strings.Repeat("ab", 32)
		pins := "geyser.url=" + src + ",geyser.checksum=" + sum
		renderBridge := func(opts string) string {
			t.Helper()
			out, err := exec.Command(helm, append(args, "--set", opts)...).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			before, bridge, ok := strings.Cut(string(out), "- name: geyser\n")
			if !ok || strings.Contains(before, "QUMINE_GEYSER_") {
				t.Fatal("expected isolated sidecar")
			}
			return bridge
		}
		plugin := "software=Paper,addons[0].kind=Plugin,addons[0].name=geysermc-floodgate,addons[0].url=https://example.org/plugin.jar,addons[0].checksum=" + sum
		bridge := renderBridge(plugin + "," + pins + ",downloadProxy=https://cache,downloadMirrors.Paper=https://paper")
		for _, want := range []string{`GEYSER_JAVA_AUTH_TYPE, value: "floodgate"`, `subPath: "plugins/floodgate", readOnly: true`, `QUMINE_GEYSER_URL, value: "` + src + `"`, `QUMINE_GEYSER_CHECKSUM, value: "` + sum + `"`, `QUMINE_DOWNLOAD_PROXY, value: "https://cache"`} {
			if !strings.Contains(bridge, want) {
				t.Errorf("missing %s", want)
			}
		}
		if cached := renderBridge(plugin + ",downloadCache=http://downloads.cache.svc:8090"); !strings.Contains(cached, `QUMINE_DOWNLOAD_CACHE, value: "http://downloads.cache.svc:8090"`) || strings.Contains(cached, "QUMINE_DOWNLOAD_PROXY") {
			t.Error("Geyser doesn't ask the download cache")
		}
		bridge = renderBridge(plugin + ",geyser.authType=online,downloadProxy=https://cache,downloadMirrors.Geyser=")
		if strings.Contains(bridge, "/floodgate") || strings.Contains(bridge, "QUMINE_DOWNLOAD_PROXY") || !strings.Contains(bridge, `GEYSER_JAVA_AUTH_TYPE, value: "online"`) {
			t.Fatal("online override retained key access or proxy")
		}
		bridge = renderBridge("software=Fabric,addons[0].kind=Mod,addons[0].name=mr-bwrnnfkb,addons[0].url=https://example.org/mod.jar,addons[0].checksum=" + sum + ",geyser.authType=floodgate")
		if !strings.Contains(bridge, `subPath: "config/floodgate", readOnly: true`) {
			t.Fatal("missing mod key mount")
		}
		for _, bad := range []string{
			"geyser.authType=offline", "geyser.authType=floodgate", plugin + ",software=Vanilla",
			"geyser.url=" + src, "geyser.checksum=" + sum, pins + "ff", strings.Replace(pins, "1344", "latest", 1),
			"software=Pumpkin", "service.type=NodePort", "service.type=LoadBalancer", "service.port=19132",
		} {
			if err := exec.Command(helm, append(args, "--set", bad)...).Run(); err == nil {
				t.Errorf("allowed %s with Geyser", bad)
			}
		}
	})
	t.Run("download routes", func(t *testing.T) {
		const cache, proxy = "QUMINE_DOWNLOAD_CACHE", "QUMINE_DOWNLOAD_PROXY"
		for _, tt := range []struct {
			values                 string
			game, geyser, upgrades string
		}{
			{"", "", "", ""},
			{",downloadCache=http://cache.example", cache, cache, cache},
			{",downloadCache=http://cache.example,downloadProxy=https://proxy.example", proxy, proxy, proxy},
			{",downloadCache=http://cache.example,downloadMirrors.Paper=", "", cache, ""},
			{",downloadCache=http://cache.example,downloadMirrors.Geyser=", cache, "", cache},
			{",downloadCache=http://cache.example,downloadMirrors.Paper=https://paper.example", proxy, cache, proxy},
		} {
			route := func(template, from, to string) string {
				t.Helper()
				out, err := exec.Command(helm, "template", "test", "../charts/server", "--kube-version", "1.35.0", "--is-upgrade", "--show-only", "templates/"+template,
					"--set", "eulaAccepted=true,software=Paper,geyser.enabled=true,addons[0].kind=Plugin,addons[0].name=example,addons[0].url=https://example.org/plugin.jar,addons[0].checksum=sha256:"+strings.Repeat("ab", 32)+tt.values, "--set-string", "version=26.3").CombinedOutput()
				if err != nil {
					t.Fatalf("%s: %v: %s", tt.values, err, out)
				}
				_, text, _ := strings.Cut(string(out), from)
				if to != "" {
					text, _, _ = strings.Cut(text, to)
				}
				switch {
				case strings.Contains(text, cache) && strings.Contains(text, proxy):
					return "both"
				case strings.Contains(text, cache):
					return cache
				case strings.Contains(text, proxy):
					return proxy
				}
				return ""
			}
			if got := route("statefulset.yaml", "containers:", "- name: geyser\n"); got != tt.game {
				t.Errorf("%q: the game uses %q, want %q", tt.values, got, tt.game)
			}
			if got := route("statefulset.yaml", "- name: geyser\n", ""); got != tt.geyser {
				t.Errorf("%q: Geyser uses %q, want %q", tt.values, got, tt.geyser)
			}
			if got := route("preflight.yaml", "containers:", ""); got != tt.upgrades {
				t.Errorf("%q: the upgrade check uses %q, want %q", tt.values, got, tt.upgrades)
			}
		}
	})
	sum := "sha512:" + strings.Repeat("ab", 64)
	t.Run("live allowlist", func(t *testing.T) {
		statefulSet := func(values string) string {
			t.Helper()
			out, err := exec.Command(helm, "template", "test", "../charts/server", "--kube-version", "1.35.0", "--show-only", "templates/statefulset.yaml", "--set", "eulaAccepted=true"+values).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			return string(out)
		}
		base := statefulSet("")
		const live = ",access.allowlist.enabled=true,access.allowlist.enforce=false,access.allowlist.players[0].name=Alex"
		if out, err := render("--set", "eulaAccepted=true"+live); err != nil || !bytes.Contains(out, []byte("Alex")) {
			t.Fatalf("allowlist missing from ConfigMap: %v %s", err, out)
		}
		if statefulSet(live) != base {
			t.Error("live allowlist edit rolled the Pod")
		}
		for _, change := range []string{"access.allowlist.enforce=true", "access.operators[0].level=2", "game.maxPlayers=42"} {
			if statefulSet(","+change) == base {
				t.Errorf("%s did not roll the Pod", change)
			}
		}
	})
	args := []string{"--set", "eulaAccepted=true", "--set", "software=Fabric", "--set-string", "version=1.21.1", "--set-string", "modpack.url=https://cdn.modrinth.com/pack.mrpack", "--set-string", "modpack.checksum=" + sum, "--set-string", "modpack.exclude[0]=mods/optional-*.jar"}
	values := filepath.Join(t.TempDir(), "world.yaml")
	if err := os.WriteFile(values, []byte(`
worldPolicy: RequireNew
newWorld:
  seed: "-42"
  levelType: minecraft:flat
  generatorSettings: '{"layers":[]}'
  generateStructures: false
configs:
  - path: config/voice.properties
    format: Properties
    set: [{key: port, value: "24454"}]
`), 0600); err != nil {
		t.Fatal(err)
	}
	args = append(args, "-f", values)
	out, err := render(args...)
	if err != nil {
		t.Fatalf("helm template: %v, %s", err, out)
	}
	cfg := load(t, out)
	if cfg.Runtime.Type != "Fabric" || cfg.Runtime.Version != "1.21.1" || cfg.Server.Software.Type != cfg.Runtime.Type || !cfg.Server.EULAAccepted {
		t.Fatalf("unexpected chart config: %+v", cfg)
	}
	if cfg.Server.WorldPolicy != "RequireNew" {
		t.Fatalf("worldPolicy = %q", cfg.Server.WorldPolicy)
	}
	if b := cfg.Server.Bootstrap; b == nil || b.NewWorld == nil || b.NewWorld.Seed != "-42" || b.NewWorld.LevelType != "minecraft:flat" || b.NewWorld.GeneratorSettings != `{"layers":[]}` || b.NewWorld.GenerateStructures == nil || *b.NewWorld.GenerateStructures {
		t.Fatalf("wrong world settings: %+v", cfg.Server.Bootstrap)
	}
	if files := cfg.Server.Configs; len(files) != 1 || files[0].Path != "config/voice.properties" || files[0].Format != "Properties" || len(files[0].Set) != 1 || files[0].Set[0].Key != "port" || files[0].Set[0].Value != "24454" {
		t.Fatalf("wrong managed files: %+v", files)
	}
	for _, bad := range []string{"worldPolicy=Unknown", "newWorld.seed=42", "newWorld.unknown=x", "configs[0].path=plugins/../x.properties", "configs[0].format=YAML", "configs[0].set[0].value=42"} {
		if _, err := render(append(args, "--set", bad)...); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if jvm := cfg.Server.JVM; !jvm.AdaptiveHeap || jvm.HeapPercentage != 75 {
		t.Fatalf("expected adaptive heap with a fallback for older agents: %+v", jvm)
	}
	for _, bad := range []string{"24", "91", "75.5"} {
		if _, err := render("--set", "eulaAccepted=true,jvm.heapPercentage="+bad); err == nil {
			t.Errorf("accepted jvm.heapPercentage=%s", bad)
		}
	}
	if pack := cfg.Server.Modpack; !cfg.Runtime.Resolve || cfg.Runtime.LoaderVersion == "" || pack == nil || pack.Checksum != sum || len(pack.Exclude) != 1 || pack.Exclude[0] != "mods/optional-*.jar" {
		t.Fatalf("chart lost a pack pin: %+v", cfg)
	}
	if _, err := render(append(args, "--set", "software=Paper")...); err == nil {
		t.Fatal("rendered a pack without a loader")
	}
	if _, err := render(append(args, "--set-string", "modpack.checksum=sha512:1234")...); err == nil {
		t.Fatal("rendered an invalid pin")
	}
	addon := []string{"--set", "eulaAccepted=true,addons[0].kind=Plugin,addons[0].name=Example,addons[0].url=https://example.com/plugin.jar,addons[0].checksum=" + sum}
	for _, candidate := range [][]string{args, addon} {
		hook, err := exec.Command(helm, append([]string{"template", "test", "../charts/server", "--is-upgrade", "--kube-version", "1.35.0", "--show-only", "templates/preflight.yaml"}, candidate...)...).CombinedOutput()
		if err != nil || !bytes.Contains(hook, []byte("kind: Job")) || !bytes.Contains(hook, []byte(sum)) || bytes.Contains(hook, []byte("persistentVolumeClaim:")) {
			t.Fatalf("expected a volume-free check for the candidate: %v %s", err, hook)
		}
	}
	// An explicit packImport: null removes the key during coalescing. It means
	// no import claim and must keep rendering.
	if out, err := exec.Command(helm, "template", "test", "../charts/server", "--is-upgrade", "--kube-version", "1.35.0",
		"--set", "eulaAccepted=true,software=Fabric,loaderVersion=0.20.1,version=1.21.1").CombinedOutput(); err != nil || !bytes.Contains(out, []byte("kind: Job")) || bytes.Contains(out, []byte("mountPath: /imports")) {
		t.Fatalf("expected a check without an import claim: %v\n%s", err, out)
	}
	t.Run("server ZIP", func(t *testing.T) {
		opts := []string{"--set", "eulaAccepted=true,software=Forge,version=1.20.1,modpack.format=ServerZip", "--set-string", "modpack.checksum=" + sum, "--set-string", "loaderVersion=47.4.28"}
		zipArgs := append(slices.Clone(opts), "--set", "modpack.file=server.zip,packImport.existingClaim=pack-input,storage.existingClaim=world-claim")
		out, err := render(zipArgs...)
		if err != nil {
			t.Fatal(err, string(out))
		}
		cfg := load(t, out)
		if cfg.Server.Modpack == nil || cfg.Server.Modpack.File != "server.zip" || cfg.Server.Modpack.Format != "ServerZip" || cfg.Server.Software.LoaderVersion != "47.4.28" {
			t.Fatalf("wrong server ZIP config: %+v", cfg)
		}
		all, err := exec.Command(helm, append([]string{"template", "test", "../charts/server", "--is-upgrade", "--kube-version", "1.35.0"}, zipArgs...)...).CombinedOutput()
		if err != nil || bytes.Count(all, []byte("mountPath: /imports, readOnly: true")) != 2 || bytes.Count(all, []byte(`claimName: "pack-input"`)) != 2 || bytes.Count(all, []byte("claimName: world-claim")) != 1 {
			t.Fatalf("expected read-only imports for preflight and startup, world only for startup: %v %s", err, all)
		}
		// Helm's regex quantifiers count runes. The import name limit is bytes.
		fullName := strings.Repeat("é", 125) + "a.zip"
		if _, err := render(append(zipArgs, "--set-string", "modpack.file="+fullName)...); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"loaderVersion=", "modpack.file=x" + fullName, "modpack.file=../outside.zip", "modpack.url=https://example.org/server.zip", "packImport.existingClaim=world-claim", "packImport.existingClaim=", "modpack.format=Modrinth"} {
			if _, err := render(append(zipArgs, "--set-string", bad)...); err == nil {
				t.Errorf("accepted %s", bad)
			}
		}
		if _, err := render(append(opts, "--set-string", "modpack.url=https://example.org/server.zip")...); err != nil {
			t.Fatal(err)
		}
		// The chart, the Operator and the agent must agree on the image, and on
		// which loader versions there are.
		for _, loader := range []string{
			"10.13.4.1614", "10.13.4.1614+lwjgl3ify.3.1.0", "10.13.4+lwjgl3ify.0.0.0", "10.13.4.1614+lwjgl3ify.3.1.999999",
			"10.13.4.1614+lwjgl3ify.03.1.0", "010.13.4.1614+lwjgl3ify.3.1.0", "10.13.4.1614+lwjgl3ify.3.1.1000000", "10.13+lwjgl3ify.3.1.0",
			"10.13.4.1614+lwjgl3ify.3.1", "10.13.4.1614+lwjgl3ify.3.1.0.1", "10.13.4.1614+Lwjgl3ify.3.1.0", "10.13.4.1614-lwjgl3ify.3.1.0", "10.13.4.1614+lwjgl3ify.3.1.0-pre", "lwjgl3ify",
		} {
			sw := runtimev1.Software{Type: runtimev1.SoftwareForge, Version: "1.7.10", LoaderVersion: loader}
			_, _, invalid := sw.Lwjgl3ify()
			out, err := exec.Command(helm, append([]string{"template", "test", "../charts/server", "--kube-version", "1.35.0"}, append(zipArgs, "--set-string", "version=1.7.10,loaderVersion="+loader)...)...).CombinedOutput()
			if (err == nil) != (invalid == nil) || err == nil && !bytes.Contains(out, fmt.Appendf(nil, "/server:java%d-v", sw.JavaMajor())) {
				t.Errorf("%s: the agent says %v and Java %d, the chart %v", loader, invalid, sw.JavaMajor(), err)
			}
		}
	})
	for _, bad := range []string{"newWorld.generateStructures=false", "configs[0].path=config/test.yml,configs[0].format=YAML,configs[0].set[0].key=flag,configs[0].set[0].value=on"} {
		if _, err := render("--set", "eulaAccepted=true,software=Bedrock,"+bad, "--set-string", "version=1.26.71.1"); err == nil {
			t.Errorf("accepted %s on Bedrock", bad)
		}
	}
	native, err := render("--set", "eulaAccepted=true", "--set-string", "newWorld.seed=00123", "--set", "software=Bedrock", "--set-string", "version=1.26.71.1", "--set-string", "bedrockPacks[0].url=https://example.com/pack.mcpack", "--set-string", "bedrockPacks[0].checksum="+sum)
	if err != nil || !bytes.Contains(native, []byte("00123")) || !bytes.Contains(native, []byte("bedrockPacks")) || !bytes.Contains(native, []byte(sum)) || bytes.Contains(native, []byte("jvm")) {
		t.Fatalf("Bedrock config: %v %s", err, native)
	}
	// Only Pumpkin can look up a native release the chart doesn't bundle.
	for _, c := range []struct {
		opts, version     string
		renders, resolves bool
	}{{"software=Pumpkin", "26.3", true, true}, {"software=Pumpkin", "26.4", true, false}, {"software=Bedrock", "1.26.0.1", false, false}} {
		out, err := render("--set", "eulaAccepted=true,"+c.opts, "--set-string", "version="+c.version)
		if (err == nil) != c.renders || bytes.Contains(out, []byte(`\"resolve\":true`)) != c.resolves {
			t.Errorf("%s %s: %v %s", c.opts, c.version, err, out)
		}
	}
	if out, err := render("--set", "eulaAccepted=true,software=Pumpkin,access.allowlist.enabled=true,properties[0].name=spawn_protection", "--set-string", "version=26.4,properties[0].value=3"); err != nil || !bytes.Contains(out, []byte("spawn_protection")) {
		t.Errorf("Pumpkin access and properties: %v %s", err, out)
	}
	if _, err := render("--set", "eulaAccepted=true,software=Bedrock,access.allowlist.enabled=true", "--set-string", "version=1.26.71.1"); err == nil {
		t.Error("accepted access lists on Bedrock")
	}
	// A portable lock deliberately chooses a non-default loader.
	lock := "runtimeLock.installSHA256=" + strings.Repeat("b", 64)
	pins := []string{"--set-string", "runtimeLock.runtime.type=Fabric", "--set-string", "runtimeLock.runtime.version=1.21.1", "--set-string", "runtimeLock.runtime.loaderVersion=0.18.2", "--set", "runtimeLock.runtime.dataVersion=3955", "--set-string", lock}
	locked, err := render(append(append(args, pins...), "--set", "jvm.heapPercentage=75")...)
	if err != nil {
		t.Fatal(err, string(locked))
	}
	cfg = load(t, locked)
	if cfg.Runtime.Resolve || cfg.Runtime.LoaderVersion != "0.18.2" || cfg.Runtime.InstallSHA256 != strings.Repeat("b", 64) {
		t.Fatalf("wrong resolved config: %+v", cfg)
	}
	if jvm := cfg.Server.JVM; jvm.AdaptiveHeap || jvm.HeapPercentage != 75 {
		t.Fatalf("explicit 75%% must stay fixed: %+v", jvm)
	}
	if _, err := render(append(append(args, pins...), "--set-string", "loaderVersion=0.20.1")...); err == nil {
		t.Fatal("accepted a conflicting lock")
	}
}
