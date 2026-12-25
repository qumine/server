// Package catalog pins content and game versions, previews upgrades and builds
// the runtime images with the MinecraftRuntimeCatalog that lists them by
// registry digest. Only Build pushes images.
package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
)

type Target struct {
	Software dist.Software
	Version  string
	Build    string
}

// ParseTargets parses <software>:<version>[@build] arguments. For a mod
// loader the build is the loader version; without one the resolver picks it.
func ParseTargets(args []string) ([]Target, error) {
	if len(args) == 0 {
		return nil, errors.New("no <software>:<version> given")
	}
	var out []Target
	for _, a := range args {
		swName, rest, ok := strings.Cut(a, ":")
		if !ok {
			return nil, fmt.Errorf("%q is not <software>:<version>", a)
		}
		sw, err := dist.ParseSoftware(swName)
		if err != nil {
			return nil, err
		}
		version, build, pinned := strings.Cut(rest, "@")
		if version == "" || pinned && build == "" {
			return nil, fmt.Errorf("%q is not <software>:<version>[@build]", a)
		}
		if (sw == dist.Vanilla || sw == dist.Bedrock) && build != "" {
			return nil, fmt.Errorf("%q: %s has no builds", a, sw)
		}
		out = append(out, Target{Software: sw, Version: version, Build: build})
	}
	return out, nil
}

type Options struct {
	Registry     string
	Repository   string
	Out          string
	Name         string // empty keeps the existing file's, or "default"
	Platform     string // with buildx, pushed directly
	AgentVersion string
	// ReleaseVersion selects the versioned tag used by the standalone chart.
	// A local catalog can use the plain runtime tags.
	ReleaseVersion string
	// Upstream allows a Java runtime to check unlisted selections within
	// the software families this catalog offers.
	Upstream bool
	Stdout   io.Writer
	Stderr   io.Writer
}

// catalogFile mirrors MinecraftRuntimeCatalog but prints deprecated
// explicitly and leaves out empty metadata.
type catalogFile struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name        string            `json:"name"`
		Annotations map[string]string `json:"annotations,omitempty"`
	} `json:"metadata"`
	Spec struct {
		Images             []imageEntry  `json:"images"`
		JavaRuntimes       []javaRuntime `json:"javaRuntimes,omitempty"`
		ImagePullSecretRef *struct {
			Name string `json:"name"`
		} `json:"imagePullSecretRef,omitempty"`
	} `json:"spec"`
}

type javaRuntime struct {
	JavaMajor int    `json:"javaMajor"`
	Image     string `json:"image"`
}

type imageEntry struct {
	Type        string `json:"type"`
	Version     string `json:"version"`
	Image       string `json:"image"`
	DataVersion int32  `json:"dataVersion"`
	Deprecated  bool   `json:"deprecated"`
	// LoaderVersion is set for Fabric, Quilt, Forge and NeoForge, as the API requires.
	LoaderVersion string `json:"loaderVersion,omitempty"`
	Build         string `json:"build,omitempty"`
}

var digestRE = regexp.MustCompile(`digest: (sha256:[a-f0-9]{64})`)

// Build publishes one image per runtime. All games on the same runtime
// point to the same immutable registry digest.
func Build(ctx context.Context, opts Options, targets []Target) error {
	if opts.ReleaseVersion != "" && !releaseVersion.MatchString(opts.ReleaseVersion) {
		return fmt.Errorf("release version %q must be MAJOR.MINOR.PATCH", opts.ReleaseVersion)
	}
	releases, err := dist.LoadReleases(VersionsFile)
	if err != nil {
		return err
	}
	selected, err := selectTargets(releases, targets)
	if err != nil {
		return err
	}
	if opts.Platform != "" && !slices.Contains(strings.Split(opts.Platform, ","), "linux/amd64") && slices.ContainsFunc(selected, func(r dist.Release) bool { return r.Software == dist.Bedrock }) {
		return errors.New("a catalog offering Bedrock must include linux/amd64")
	}
	cat, err := loadCatalog(opts.Out, opts.Name)
	if err != nil {
		return err
	}
	refs := map[string]string{}
	for _, r := range selected {
		group := r.Runtime()
		ref := refs[group]
		if ref == "" {
			ref, err = publish(ctx, opts, group)
			if err != nil {
				return fmt.Errorf("%s: %w", group, err)
			}
			refs[group] = ref
		}
		entry := entryFor(*r.RuntimeInfo(), ref)
		if err := upsert(cat, entry); err != nil {
			return err
		}
		fmt.Fprintf(opts.Stdout, "%s %s%s → %s (%s)\n", entry.Type, entry.Version, loaderNote(entry.LoaderVersion), group, ref)
	}
	if opts.Upstream {
		// Preserve existing groups on a partial publication, replacing a
		// digest only for a group we built successfully.
		for _, r := range selected {
			if r.JavaMajor == 0 {
				continue
			}
			rt := javaRuntime{JavaMajor: r.JavaMajor, Image: refs[r.Runtime()]}
			i := slices.IndexFunc(cat.Spec.JavaRuntimes, func(old javaRuntime) bool { return old.JavaMajor == rt.JavaMajor })
			if i < 0 {
				cat.Spec.JavaRuntimes = append(cat.Spec.JavaRuntimes, rt)
			} else {
				cat.Spec.JavaRuntimes[i] = rt
			}
		}
		slices.SortFunc(cat.Spec.JavaRuntimes, func(a, b javaRuntime) int { return cmp.Compare(a.JavaMajor, b.JavaMajor) })
	} else {
		cat.Spec.JavaRuntimes = nil
	}
	slices.SortFunc(cat.Spec.Images, func(a, b imageEntry) int {
		return cmp.Or(strings.Compare(a.Type, b.Type), strings.Compare(a.Version, b.Version))
	})
	data, err := yaml.Marshal(cat)
	if err != nil {
		return err
	}
	header := "# Generated by `go run ./cmd/catalog build`. Images are pinned by registry digest.\n"
	return datadir.WriteFileAtomic(opts.Out, append([]byte(header), data...), 0o644)
}

func loaderNote(v string) string {
	if v == "" {
		return ""
	}
	return ", loader " + v
}

// loadCatalog reads the catalog at path, or starts one if the file is
// missing. It refuses a file with another name than a given one.
func loadCatalog(path, name string) (*catalogFile, error) {
	cat := &catalogFile{APIVersion: "qumine.io/v1alpha1", Kind: "MinecraftRuntimeCatalog"}
	cat.Metadata.Name = cmp.Or(name, "default")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cat, nil
	}
	if err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(data, cat); err != nil {
		return nil, fmt.Errorf("existing catalog %s: %w", path, err)
	}
	if name != "" && cat.Metadata.Name != name {
		return nil, fmt.Errorf("existing catalog %s is named %q, not %q: omit --name to update it, or choose another --out", path, cat.Metadata.Name, name)
	}
	return cat, nil
}

// upsert replaces the entry of the same type and version, refusing a
// decreasing dataVersion like the API.
func upsert(cat *catalogFile, e imageEntry) error {
	for i, old := range cat.Spec.Images {
		if old.Type == e.Type && old.Version == e.Version {
			if e.DataVersion < old.DataVersion {
				return fmt.Errorf("%s %s: data version would decrease from %d to %d", e.Type, e.Version, old.DataVersion, e.DataVersion)
			}
			e.Deprecated = old.Deprecated
			cat.Spec.Images[i] = e
			return nil
		}
	}
	cat.Spec.Images = append(cat.Spec.Images, e)
	return nil
}

// Validate every requested game before pushing any image.
func selectTargets(releases dist.Releases, targets []Target) ([]dist.Release, error) {
	seen := map[string]bool{}
	var selected []dist.Release
	for _, t := range targets {
		key := string(t.Software) + ":" + t.Version
		if seen[key] {
			return nil, fmt.Errorf("duplicate catalog entry %s", key)
		}
		seen[key] = true
		r, err := releases.Lookup(t.Software, t.Version)
		if err != nil {
			return nil, err
		}
		if t.Build != "" && t.Build != r.Selection() {
			return nil, fmt.Errorf("%s: %s is not the locked build, run catalog lock first", key, t.Build)
		}
		selected = append(selected, r)
	}
	return selected, nil
}

func publish(ctx context.Context, opts Options, group string) (string, error) {
	repo := opts.Registry + "/" + opts.Repository
	tag := imageTag(repo, group, opts.ReleaseVersion)
	buildArgs := []string{"--build-arg", "RUNTIME=" + group, "--build-arg", "AGENT_VERSION=" + opts.AgentVersion, "-t", tag}
	var digest string
	if opts.Platform != "" {
		f, err := os.CreateTemp("", "catalog-*.json")
		if err != nil {
			return "", err
		}
		meta := f.Name()
		f.Close()
		defer os.Remove(meta)
		args := append([]string{"buildx", "build", "--platform", opts.Platform, "--push", "--sbom=true", "--metadata-file", meta}, buildArgs...)
		if _, err := docker(ctx, opts.Stderr, append(args, ".")...); err != nil {
			return "", err
		}
		b, err := os.ReadFile(meta)
		if err != nil {
			return "", fmt.Errorf("reading buildx metadata: %w", err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			return "", fmt.Errorf("reading buildx metadata: %w", err)
		}
		digest, _ = m["containerimage.digest"].(string)
		if !strings.HasPrefix(digest, "sha256:") {
			return "", fmt.Errorf("buildx metadata has no image digest (got %q)", digest)
		}
	} else {
		if _, err := docker(ctx, opts.Stderr, append(append([]string{"build"}, buildArgs...), ".")...); err != nil {
			return "", err
		}
		pushOut, err := docker(ctx, opts.Stderr, "push", tag)
		if err != nil {
			return "", err
		}
		m := digestRE.FindAllStringSubmatch(pushOut, -1)
		if len(m) == 0 {
			return "", fmt.Errorf("no digest in the output of docker push:\n%s", pushOut)
		}
		digest = m[len(m)-1][1]
	}
	ref := repo + "@" + digest
	if _, err := docker(ctx, opts.Stderr, "buildx", "imagetools", "inspect", ref); err != nil {
		return "", fmt.Errorf("registry does not serve %s: %w", ref, err)
	}
	return ref, nil
}

// Each catalog entry carries the game metadata even when its image is shared.
func entryFor(ri config.RuntimeInfo, ref string) imageEntry {
	return imageEntry{Type: string(ri.Type), Version: ri.Version, Image: ref, DataVersion: ri.DataVersion, LoaderVersion: ri.LoaderVersion, Build: ri.Build}
}

var releaseVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// Release images carry the QuMine version so a new agent never overwrites an
// earlier release's image for the same runtime.
func imageTag(repo, group, release string) string {
	tag := repo + ":" + group
	if release != "" {
		tag += "-v" + release
	}
	return tag
}

func docker(ctx context.Context, stderr io.Writer, args ...string) (string, error) {
	fmt.Fprintf(stderr, "+ docker %s\n", strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, "docker", args...)
	var outBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w", args[0], err)
	}
	return outBuf.String(), nil
}
