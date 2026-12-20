package config

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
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
	if _, err := render(); err == nil {
		t.Fatal("rendered without EULA acceptance")
	}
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
	t.Run("Geyser Standalone", func(t *testing.T) {
		args := []string{"template", "test", "../charts/server", "--kube-version", "1.35.0", "--set", "eulaAccepted=true,geyser.enabled=true,software=Vanilla", "--set-string", "version=26.3"}
		out, err := exec.Command(helm, args...).CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte(`args: ["geyser"]`)) || !bytes.Contains(out, []byte(`GEYSER_JAVA_AUTH_TYPE, value: "online"`)) || bytes.Count(out, []byte("targetPort: bedrock-rtc")) != 2 {
			t.Fatalf("invalid Vanilla bridge: %v\n%s", err, out)
		}
		for _, bad := range []string{"software=Bedrock", "service.type=NodePort", "service.type=LoadBalancer", "service.port=19132"} {
			if err := exec.Command(helm, append(args, "--set", bad)...).Run(); err == nil {
				t.Errorf("allowed %s with Geyser", bad)
			}
		}
	})
	sum := "sha512:" + strings.Repeat("ab", 64)
	args := []string{"--set", "eulaAccepted=true", "--set", "software=Fabric", "--set-string", "version=1.21.1", "--set-string", "modpack.url=https://cdn.modrinth.com/pack.mrpack", "--set-string", "modpack.checksum=" + sum, "--set-string", "modpack.exclude[0]=mods/optional-*.jar"}
	out, err := render(args...)
	if err != nil {
		t.Fatalf("helm template: %v, %s", err, out)
	}
	var cm struct{ Data map[string]string }
	if err := yaml.Unmarshal(out, &cm); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range []string{"config.json", "access.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(cm.Data[name]), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := LoadConfig(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.Type != "Fabric" || cfg.Runtime.Version != "1.21.1" || cfg.Server.Software.Type != cfg.Runtime.Type || !cfg.Server.EULAAccepted {
		t.Fatalf("unexpected chart config: %+v", cfg)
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
	hook, err := exec.Command(helm, append([]string{"template", "test", "../charts/server", "--is-upgrade", "--kube-version", "1.35.0", "--show-only", "templates/preflight.yaml"}, args...)...).CombinedOutput()
	if err != nil || !bytes.Contains(hook, []byte("kind: Job")) || !bytes.Contains(hook, []byte(sum)) || bytes.Contains(hook, []byte("persistentVolumeClaim:")) {
		t.Fatalf("expected a volume-free check for the candidate: %v %s", err, hook)
	}
	native, err := render("--set", "eulaAccepted=true", "--set", "software=Bedrock", "--set-string", "version=1.26.71.1", "--set-string", "bedrockPacks[0].url=https://example.com/pack.mcpack", "--set-string", "bedrockPacks[0].checksum="+sum)
	if err != nil || !bytes.Contains(native, []byte("bedrockPacks")) || !bytes.Contains(native, []byte(sum)) {
		t.Fatalf("Bedrock config: %v %s", err, native)
	}
	// A portable lock deliberately chooses a non-default loader.
	lock := "runtimeLock.installSHA256=" + strings.Repeat("b", 64)
	pins := []string{"--set-string", "runtimeLock.runtime.type=Fabric", "--set-string", "runtimeLock.runtime.version=1.21.1", "--set-string", "runtimeLock.runtime.loaderVersion=0.18.2", "--set", "runtimeLock.runtime.dataVersion=3955", "--set-string", lock}
	locked, err := render(append(args, pins...)...)
	if err != nil {
		t.Fatal(err, string(locked))
	}
	if err := yaml.Unmarshal(locked, &cm); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(cm.Data["config.json"]), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig(filepath.Join(dir, "config.json"))
	if err != nil || cfg.Runtime.Resolve || cfg.Runtime.LoaderVersion != "0.18.2" || cfg.Runtime.InstallSHA256 != strings.Repeat("b", 64) {
		t.Fatalf("wrong resolved config: %+v %v", cfg, err)
	}
	if _, err := render(append(append(args, pins...), "--set-string", "loaderVersion=0.20.1")...); err == nil {
		t.Fatal("accepted a conflicting lock")
	}

	if _, _, err := LoadAccess(filepath.Join(dir, "access.json")); err != nil {
		t.Fatal(err)
	}
}
