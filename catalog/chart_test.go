package catalog

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/dist"
)

// TestChartReleaseImages compares what the chart requests with the exact
// target list and tag builder used to publish a release. No registry needed.
func TestChartReleaseImages(t *testing.T) {
	helm := os.Getenv("HELM")
	if helm == "" {
		t.Skip("make chart sets HELM")
	}
	const chart = "../charts/server"
	metadata, err := os.ReadFile(chart + "/Chart.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var info struct{ Version, AppVersion string }
	if err := yaml.Unmarshal(metadata, &info); err != nil {
		t.Fatal(err)
	}
	if info.AppVersion != info.Version || !releaseVersion.MatchString(info.AppVersion) {
		t.Fatalf("chart version %q and appVersion %q must match the release", info.Version, info.AppVersion)
	}

	render := func(args ...string) string {
		t.Helper()
		cmd := []string{"template", "test", chart, "--kube-version", "1.35.0", "--show-only", "templates/statefulset.yaml", "--set", "eulaAccepted=true"}
		out, err := exec.Command(helm, append(cmd, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("helm template: %v, %s", err, out)
		}
		for line := range strings.Lines(string(out)) {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "image: "); ok {
				return strings.Trim(value, `"`)
			}
		}
		t.Fatal("no image in the server StatefulSet")
		return ""
	}

	data, err := os.ReadFile("release.txt")
	if err != nil {
		t.Fatal(err)
	}
	targets, err := ParseTargets(strings.Fields(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	releases, err := dist.LoadReleases("../" + VersionsFile)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := selectTargets(releases, targets)
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != len(releases) {
		t.Errorf("manifest has %d entries, release lists %d", len(releases), len(selected))
	}
	published := make(map[string]bool)
	for i, target := range targets {
		if target.Software != dist.Vanilla && target.Software != dist.Bedrock && target.Build == "" {
			t.Errorf("pin a build or loader for %s %s", target.Software, target.Version)
		}
		want := imageTag("ghcr.io/qumine/server", selected[i].Runtime(), info.AppVersion)
		published[want] = true
		got := render("--set", "software="+string(target.Software.Type()), "--set-string", "version="+target.Version)
		if got != want {
			t.Errorf("chart requests %q, release builds %q", got, want)
		}
	}
	if len(published) != 6 {
		t.Errorf("expected six shared images, got %v", published)
	}
	// Versions absent from the catalog still need to select the right
	// shared image. Cover each Java transition and both legacy exceptions.
	for _, s := range []runtimev1.Software{
		{Type: "Forge", Version: "1.12.1"}, {Type: "Paper", Version: "1.15.2"},
		{Type: "Vanilla", Version: "1.20.4"}, {Type: "Fabric", Version: "1.20.5"},
		{Type: "Quilt", Version: "1.21.4"}, {Type: "Vanilla", Version: "26.4.1"},
	} {
		want := imageTag("ghcr.io/qumine/server", "java"+strconv.Itoa(s.JavaMajor()), info.AppVersion)
		got := render("--set", "software="+string(s.Type), "--set-string", "version="+s.Version)
		if got != want || !published[want] {
			t.Fatalf("%+v selects %q, want a published %q", s, got, want)
		}
	}
	if image := render(); !published[image] {
		t.Errorf("default image %q is not built by this release", image)
	}
}
