package catalog

import (
	"archive/zip"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/qumine/server/addons"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/config"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/modpack"
	"github.com/qumine/server/modpack/mrpack"
	"github.com/qumine/server/zipguard"
)

type Pin struct {
	URL, Claim, Target, Name string
	Downloader               fetch.Downloader
}

var gameRelease = regexp.MustCompile(`^(1|[2-9][0-9]+)\.[0-9]+(\.[0-9]+)?$`)
var claimName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

func publicSource(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.HasPrefix(raw, "https://") && u.Hostname() != "" && u.User == nil && !strings.ContainsAny(raw, "?# \\") && !strings.ContainsAny(u.Path, "?#\r\n")
}

func (p Pin) Run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("supply one .mrpack, server ZIP, JAR or exact Modrinth version URL")
	}
	name := args[0]
	ext := strings.ToLower(filepath.Ext(name))
	if strings.Contains(name, "://") {
		if p.URL != "" || p.Claim != "" {
			return errors.New("a Modrinth version URL already specifies the source")
		}
		var err error
		name, p.URL, err = p.modrinth(ctx, name)
		if err != nil {
			return err
		}
		defer os.Remove(name)
		ext = strings.ToLower(filepath.Ext(p.URL))
	}
	if p.Claim != "" {
		if ext != ".zip" || p.URL != "" || len(p.Claim) > 253 || !claimName.MatchString(p.Claim) {
			return errors.New("--claim requires a separate PVC name and a local server ZIP without --url")
		}
	} else if !publicSource(p.URL) || versionPage.MatchString(p.URL) || versionAPI.MatchString(p.URL) {
		return errors.New("supply --url with a public HTTPS download without credentials, query or fragment, or --claim for a server ZIP")
	}
	if ext != ".mrpack" && ext != ".zip" && ext != ".jar" {
		return errors.New("expected .mrpack, .zip or .jar")
	}
	limit := sizeLimit(ext)
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return errors.New("expected a regular file within the runtime size limit")
	}
	var sw runtimev1.Software
	if ext == ".mrpack" {
		sw, err = p.packSoftware(f, info.Size())
	} else {
		sw, err = p.software(ext)
	}
	if err != nil {
		return err
	}
	h := sha512.New()
	if n, err := io.Copy(h, io.LimitReader(f, limit+1)); err != nil || n != info.Size() {
		return errors.New("cannot hash input or size changed")
	}
	sum := fmt.Sprintf("sha512:%x", h.Sum(nil))
	return p.writeValues(ctx, out, localArtifact{f, info.Size()}, sw, ext, filepath.Base(name), sum)
}

func (p Pin) writeValues(ctx context.Context, out io.Writer, artifact localArtifact, sw runtimev1.Software, ext, base, sum string) error {
	var cfg runtimev1.Config
	s := &cfg.Server
	s.Software = sw
	s.Game.MaxPlayers = 20
	s.TimeZone = "UTC"
	s.ProxyProtocol = runtimev1.ProxyProtocolNone
	s.JVM.HeapPercentage = 75
	s.JVM.GarbageCollector = runtimev1.GarbageCollectorG1
	values := map[string]any{"software": sw.Type, "version": sw.Version}
	if sw.LoaderVersion != "" {
		values["loaderVersion"] = sw.LoaderVersion
	}
	if ext == ".jar" {
		if p.Name == "" {
			return errors.New("supply --name for the installed JAR")
		}
		kind := runtimev1.AddonMod
		if sw.Type.PaperLike() {
			kind = runtimev1.AddonPlugin
			if err := zipguard.CheckJar(artifact.file, artifact.size); err != nil {
				return fmt.Errorf("invalid plugin JAR: %w", err)
			}
			z, err := zip.NewReader(artifact.file, artifact.size)
			if err != nil || !slices.ContainsFunc(z.File, func(entry *zip.File) bool {
				return entry.Name == "plugin.yml" || entry.Name == "paper-plugin.yml"
			}) {
				return errors.New("invalid plugin JAR")
			}
		}
		s.Addons = []runtimev1.Addon{{Name: p.Name, Kind: kind, URL: p.URL, Checksum: sum}}
		values["addons"] = s.Addons
	} else {
		if p.Name != "" {
			return errors.New("--name applies only to JARs")
		}
		m := &runtimev1.Modpack{URL: p.URL, Checksum: sum}
		if ext == ".zip" {
			m.Format = runtimev1.ModpackServerZip
		}
		if p.Claim != "" {
			m.File = base
			values["packImport"] = map[string]string{"existingClaim": p.Claim}
		}
		s.Modpack = m
		values["modpack"] = m
	}
	if err := config.Validate(&cfg); err != nil {
		return fmt.Errorf("invalid content settings, check addon name, source and target: %w", err)
	}
	// Run the agent's checks offline, including checksum verification. Never
	// fetch a user-supplied URL or touch the agent's imports or data directory.
	dl := fetch.Downloader{Client: &http.Client{Transport: artifact}}
	if s.Modpack != nil {
		spec := *s.Modpack
		spec.URL, spec.File = "https://local.invalid/archive", ""
		syncer := modpack.Syncer{Downloader: dl}
		plan, err := syncer.Check(ctx, &spec, modpack.Software{Type: sw.Type, Version: sw.Version, LoaderVersion: sw.LoaderVersion}, nil)
		if err != nil {
			return fmt.Errorf("invalid pack or incompatible Minecraft or loader version: %w", err)
		}
		plan.Close()
	} else if err := addons.Check(ctx, dl, sw, s.Addons, nil, nil, nil); err != nil {
		return fmt.Errorf("invalid JAR or incompatible target: %w", err)
	}
	data, err := yaml.Marshal(values)
	if err != nil {
		return err
	}
	_, err = out.Write(data)
	return err
}

// sizeLimit repeats the agent's caps in modpack and addons.
func sizeLimit(ext string) int64 {
	if ext == ".zip" {
		return 2 << 30
	}
	return 1 << 30
}

type localArtifact struct {
	file *os.File
	size int64
}

func (a localArtifact) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, ContentLength: a.size, Body: io.NopCloser(io.NewSectionReader(a.file, 0, a.size))}, nil
}

func (p Pin) packSoftware(f *os.File, size int64) (runtimev1.Software, error) {
	var sw runtimev1.Software
	if p.Target != "" {
		return sw, errors.New("omit --target for a .mrpack with embedded pins")
	}
	pack, err := mrpack.Open(f, size)
	if err != nil {
		return sw, fmt.Errorf("invalid Modrinth pack: %w", err)
	}
	loader, v, err := pack.Index().Loader()
	if err != nil {
		return sw, fmt.Errorf("pack must specify exactly one supported loader: %w", err)
	}
	sw.Type, sw.Version, sw.LoaderVersion = loader, pack.Index().Dependencies["minecraft"], v
	return checkedSoftware(sw, ".mrpack")
}

func (p Pin) software(ext string) (runtimev1.Software, error) {
	var sw runtimev1.Software
	targets, err := ParseTargets([]string{p.Target})
	if err != nil {
		return sw, fmt.Errorf("supply --target software:version[@loader] for a server ZIP or JAR: %w", err)
	}
	t := targets[0]
	sw.Type, sw.Version, sw.LoaderVersion = t.Software.Type(), t.Version, t.Build
	return checkedSoftware(sw, ext)
}

func checkedSoftware(sw runtimev1.Software, ext string) (runtimev1.Software, error) {
	if !gameRelease.MatchString(sw.Version) || !runtimev1.ValidPin(sw.Version) {
		return sw, errors.New("expected an exact Minecraft release")
	}
	if ext == ".jar" && sw.Type.PaperLike() && sw.LoaderVersion == "" {
		return sw, nil
	}
	if !sw.Type.ModLoader() || !runtimev1.ValidPin(sw.LoaderVersion) {
		return sw, errors.New("mods and packs require an exact loader, e.g. fabric:1.21.1@0.20.1, plugins use e.g. paper:26.3")
	}
	return sw, nil
}
