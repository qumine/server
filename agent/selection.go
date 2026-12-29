package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/modpack"
)

// loadImage only reads metadata shipped in the image. Fetching a pack or
// resolving an upstream version belongs after liveness and cancellation
// are available. Custom, already-prepared images stay fixed.
func loadImage(cfg *runtimev1.Config, versions, infoPath string, log *slog.Logger) (*config.RuntimeInfo, dist.Releases, error) {
	sw, rt := cfg.Server.Software, cfg.Runtime
	if os.Getenv("QUMINE_RUNTIME") != "" || versions != "" {
		rs, err := dist.LoadReleases(cmp.Or(versions, "/opt/qumine/versions.json"))
		if err != nil {
			return nil, nil, fail(agentv1.ReasonInvalidConfig, err)
		}
		if !runtimev1.ValidPin(sw.Version) || rt.Type != "" && rt.Type != sw.Type || rt.Version != "" && rt.Version != sw.Version {
			return nil, nil, fail(agentv1.ReasonInvalidConfig, errors.New("choose an exact game and version matching the configured runtime"))
		}
		return &config.RuntimeInfo{Type: sw.Type, Version: sw.Version, LoaderVersion: rt.LoaderVersion}, rs, nil
	}
	if sw.Type.Native() || rt.Type.Native() {
		return nil, nil, fail(agentv1.ReasonInvalidConfig, errors.New("use the native runtime image for Bedrock and Pumpkin"))
	}
	ri, err := config.LoadRuntimeInfo(infoPath)
	if err != nil {
		return nil, nil, fail(agentv1.ReasonInvalidConfig, err)
	}
	if rt.InstallSHA256 != "" || sw.LoaderVersion != "" && sw.LoaderVersion != ri.LoaderVersion || sw.Build != "" && sw.Build != ri.Build {
		return nil, nil, fail(agentv1.ReasonInvalidConfig, errors.New("the prepared image cannot change loader or build"))
	}
	if cfg.Server.Modpack != nil && (sw.Type != ri.Type || sw.Version != "" && sw.Version != ri.Version) {
		return nil, nil, fail(agentv1.ReasonModpackIncompatible, errors.New("the prepared image cannot run the requested game and loader"))
	}
	if rt.Type != "" && ri.Type != "" && rt.Type != ri.Type ||
		rt.Version != "" && ri.Version != "" && rt.Version != ri.Version ||
		rt.LoaderVersion != "" && ri.LoaderVersion != rt.LoaderVersion ||
		rt.DataVersion != 0 && ri.DataVersion != rt.DataVersion {
		log.Warn("the image does not match the configured runtime", "image", ri.Type, "config", rt.Type)
	}
	if err := checkJava(cfg, ri.JavaMajor); err != nil {
		return nil, nil, err
	}
	return ri, nil, nil
}

func checkJava(cfg *runtimev1.Config, major int) error {
	if major > 0 && major < 17 && cfg.Server.JVM.GarbageCollector == runtimev1.GarbageCollectorZGC {
		return fail(agentv1.ReasonInvalidConfig, errors.New("select G1 for legacy Java images below Java 17"))
	}
	return nil
}

// An explicit server pin is a constraint. A catalog that has not opted in
// to resolution, and an already resolved deployment, enforce their pin.
func packTarget(cfg *runtimev1.Config, ri *config.RuntimeInfo, rs dist.Releases) modpack.Software {
	sw := cfg.Server.Software
	target := modpack.Software{Type: sw.Type, Version: cmp.Or(sw.Version, ri.Version), LoaderVersion: ri.LoaderVersion}
	if rs != nil {
		if sw.LoaderVersion != "" {
			target.LoaderVersion = sw.LoaderVersion
		} else if flexible(cfg.Runtime) {
			target.ResolveLoader = true
		}
	}
	return target
}

func flexible(rt runtimev1.Runtime) bool {
	return rt.InstallSHA256 == "" && (rt.Resolve || rt.Image == "" && rt.LoaderVersion == "" && rt.Build == "")
}

// Choose the exact loader requested by the pack. An unlisted version can
// be resolved, but a corrupt pin or conflicting user selection is fatal.
func resolveRelease(ctx context.Context, c *dist.Client, rs dist.Releases, cfg *runtimev1.Config, plan *modpack.Plan, d *datadir.Dir) (dist.Release, error) {
	sw, rt := cfg.Server.Software, cfg.Runtime
	soft, err := dist.ParseSoftware(string(sw.Type))
	if err != nil {
		return dist.Release{}, err
	}
	pin := cmp.Or(sw.LoaderVersion, sw.Build)
	if plan != nil {
		pin = plan.LoaderVersion
	}
	if selected := cmp.Or(rt.LoaderVersion, rt.Build); selected != "" && !rt.Resolve {
		if pin != "" && pin != selected {
			return dist.Release{}, fmt.Errorf("%s %s requests %s, but this runtime is pinned to %s", sw.Type, sw.Version, pin, selected)
		}
		pin = selected
	}
	c.PurpurSHA256 = sw.BuildSHA256
	r, found, err := rs.Find(soft, sw.Version, pin)
	if err != nil {
		return dist.Release{}, err
	}
	if found && sw.BuildSHA256 != "" && r.Digest != sw.BuildSHA256 {
		return dist.Release{}, errors.New("buildSHA256 does not match the bundled release")
	}
	switch {
	case rt.InstallSHA256 != "":
		// The operator passes a concrete pin. A verified warm boot needs
		// neither an upstream request nor an installer.
		if !found || r.InstallSHA256 != rt.InstallSHA256 {
			r = dist.Release{Software: soft, Version: sw.Version, LoaderVersion: rt.LoaderVersion, Build: rt.Build, JavaMajor: runtimev1.Software{Type: sw.Type, Version: sw.Version, LoaderVersion: rt.LoaderVersion}.JavaMajor(), DataVersion: rt.DataVersion, InstallSHA256: rt.InstallSHA256}
		}
	case found:
	case sw.Type == runtimev1.SoftwareBedrock || !rt.Resolve && rt.Image != "":
		return dist.Release{}, fmt.Errorf("no permitted pin for %s %s %s in this release", sw.Type, sw.Version, pin)
	default:
		// Preserve a concrete choice on standalone restarts. Read only
		// version strings, never URLs, commands or checksums from /data.
		if pin == "" && d != nil {
			var last softwareMarker
			if err := d.LoadState("software.json", &last); err != nil {
				return dist.Release{}, err
			}
			if last.Type == sw.Type && last.Version == sw.Version {
				if sw.Type.ModLoader() {
					pin = last.LoaderVersion
				} else if sw.Type.PaperLike() || sw.Type == runtimev1.SoftwarePumpkin {
					pin = last.Build
				}
			}
		}
		a, err := c.Resolve(ctx, soft, sw.Version, pin)
		if err != nil {
			target := string(sw.Type) + " " + sw.Version
			if pin != "" {
				target += "@" + pin
			}
			return dist.Release{}, fmt.Errorf("resolving %s: %w", target, err)
		}
		// Pumpkin's release is pinned before anything is installed. A Java
		// installation gets its digest from preparing it.
		r = dist.Release{Artifact: *a, DataVersion: rt.DataVersion, InstallSHA256: a.ReleaseSHA256}
	}
	if rt.DataVersion != 0 && r.DataVersion != rt.DataVersion {
		return dist.Release{}, fmt.Errorf("catalog data version %d does not match %s %s (%d)", rt.DataVersion, sw.Type, sw.Version, r.DataVersion)
	}
	if image := os.Getenv("QUMINE_RUNTIME"); image != "" {
		if err := r.CheckRuntime(image); err != nil {
			return dist.Release{}, err
		}
	}
	return r, nil
}
