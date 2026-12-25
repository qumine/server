package catalog

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qumine/server/config"
	"github.com/qumine/server/dist"
)

func TestParseTargets(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []Target // nil: refused
	}{
		{"a pinned build, software in any case", []string{"Folia:1.21.11@12"}, []Target{{Software: dist.Folia, Version: "1.21.11", Build: "12"}}},
		{"several, in order", []string{"vanilla:26.3", "paper:26.3@100"},
			[]Target{{Software: dist.Vanilla, Version: "26.3"}, {Software: dist.Paper, Version: "26.3", Build: "100"}}},
		{"none", nil, nil},
		{"no version", []string{"paper"}, nil},
		{"an empty version", []string{"paper:"}, nil},
		{"an empty build", []string{"paper:26.3@"}, nil},
		{"unknown software", []string{"unknown:1.20.1"}, nil},
		{"a vanilla build", []string{"vanilla:26.3@5"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseTargets(tc.args)
			if (err == nil) != (tc.want != nil) || !slices.Equal(got, tc.want) {
				t.Errorf("ParseTargets(%q) = %+v, %v; want %+v", tc.args, got, err, tc.want)
			}
		})
	}
}

// TestUpsert checks the rule for an image built again into an existing
// catalog: it replaces the entry of its software and version, keeps it
// deprecated, and never lowers its data version, which the API refuses.
func TestUpsert(t *testing.T) {
	paper := imageEntry{Type: "Paper", Version: "26.3", Image: "r/server@sha256:01", DataVersion: 5023}
	old := imageEntry{Type: "NeoForge", Version: "1.21.1", Image: "r/server@sha256:02", DataVersion: 3955, LoaderVersion: "21.1.200", Deprecated: true}
	for _, tc := range []struct {
		name string
		add  imageEntry
		want []imageEntry // nil: refused, the catalog unchanged
	}{
		{"a new version is added",
			imageEntry{Type: "Paper", Version: "26.4", Image: "r/server@sha256:03", DataVersion: 5100},
			[]imageEntry{paper, old, {Type: "Paper", Version: "26.4", Image: "r/server@sha256:03", DataVersion: 5100}}},
		{"the same software and version is replaced",
			imageEntry{Type: "Paper", Version: "26.3", Image: "r/server@sha256:05", DataVersion: 5024},
			[]imageEntry{{Type: "Paper", Version: "26.3", Image: "r/server@sha256:05", DataVersion: 5024}, old}},
		{"a new loader replaces the same game version and keeps its deprecation",
			entryFor(config.RuntimeInfo{Type: "NeoForge", Version: "1.21.1", DataVersion: 3955, LoaderVersion: "21.1.268"}, "r/server@sha256:07"),
			[]imageEntry{paper, {Type: "NeoForge", Version: "1.21.1", Image: "r/server@sha256:07", DataVersion: 3955, LoaderVersion: "21.1.268", Deprecated: true}}},
		{"the same version of other software is added",
			imageEntry{Type: "Fabric", Version: "26.3", Image: "r/server@sha256:09", DataVersion: 5023, LoaderVersion: "0.20.1"},
			[]imageEntry{paper, old, {Type: "Fabric", Version: "26.3", Image: "r/server@sha256:09", DataVersion: 5023, LoaderVersion: "0.20.1"}}},
		{"a lower data version is refused",
			imageEntry{Type: "Paper", Version: "26.3", Image: "r/server@sha256:08", DataVersion: 5022}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cat := &catalogFile{}
			cat.Spec.Images = []imageEntry{paper, old}
			err := upsert(cat, tc.add)
			want := tc.want
			if want == nil {
				want = []imageEntry{paper, old}
			}
			if (err == nil) != (tc.want != nil) || !slices.Equal(cat.Spec.Images, want) {
				t.Errorf("upsert = %v, images %+v; want %+v", err, cat.Spec.Images, want)
			}
		})
	}
}

// kubectl apply updates the catalog a file names, so a rebuild must not
// quietly write another one than --name asked for.
func TestCatalogName(t *testing.T) {
	staging := filepath.Join(t.TempDir(), "catalog.yaml")
	if err := os.WriteFile(staging, []byte("metadata: {name: staging}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "catalog.yaml")
	for _, tc := range []struct{ file, name, want string }{ // want "": refused
		{staging, "", "staging"},
		{staging, "staging", "staging"},
		{staging, "default", ""},
		{missing, "", "default"},
		{missing, "staging", "staging"},
	} {
		cat, err := loadCatalog(tc.file, tc.name)
		if (err == nil) != (tc.want != "") || err == nil && cat.Metadata.Name != tc.want {
			t.Errorf("--name %q with %s: %+v, %v; want %q", tc.name, tc.file, cat, err, tc.want)
		}
	}
}

func TestSharedRelease(t *testing.T) {
	releases, err := dist.LoadReleases("../" + VersionsFile)
	if err != nil {
		t.Fatal(err)
	}
	targets, err := ParseTargets([]string{"paper:26.3@277", "fabric:26.4@0.20.1", "bedrock:1.26.71.1", "pumpkin:26.4@0.3.0"})
	if err != nil {
		t.Fatal(err)
	}
	selected, err := selectTargets(releases, targets)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"java25", "java25", "native", "native"} {
		if got := imageTag("r/server", selected[i].Runtime(), "0.1.0"); got != "r/server:"+want+"-v0.1.0" {
			t.Fatalf("tag %d: %s", i, got)
		}
	}
	if _, err = selectTargets(releases, append(targets, targets[0])); err == nil {
		t.Error("accepted duplicate catalog key")
	}
	targets[0].Build = "276"
	if _, err = selectTargets(releases, targets); err == nil {
		t.Error("accepted stale pin")
	}
	if err := Build(t.Context(), Options{ReleaseVersion: "v0.1.0"}, nil); err == nil || !strings.Contains(err.Error(), "release version") {
		t.Fatalf("invalid release version: %v", err)
	}
}
