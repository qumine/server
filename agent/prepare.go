package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/access"
	"github.com/qumine/server/addons"
	"github.com/qumine/server/backup"
	"github.com/qumine/server/bedrock"
	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/modpack"
	"github.com/qumine/server/setup"
	"github.com/qumine/server/world"
)

// prepare fills the data directory and installs the runtime. retryAccess
// reports a failed player lookup, which ApplyLive retries.
func prepare(ctx context.Context, opts Options, cfg *runtimev1.Config, acc *runtimev1.Access, ri *config.RuntimeInfo, d *datadir.Dir) (retryAccess bool, err error) {
	log := opts.Log
	srv := cfg.Server
	if err := noteHost(d, opts.hostname); err != nil {
		return false, fail(agentv1.ReasonPrepareFailed, err)
	}

	packs := &modpack.Syncer{Dir: d, Downloader: opts.Downloader, Log: log}
	packPlan, err := packs.Check(ctx, srv.Modpack, packTarget(cfg, ri, opts.releases), addons.Owns(srv.Addons))
	if err != nil {
		return false, packFailure(err)
	}
	defer packPlan.Close()
	cache := fetch.NewCache(os.Getenv(runtimev1.EnvDownloadCache))
	if cache == nil && os.Getenv(runtimev1.EnvDownloadCache) != "" {
		log.Warn("downloading directly: " + runtimev1.EnvDownloadCache + " isn't an HTTP(S) base URL without credentials, query and fragment")
	}
	c := dist.Client{Observe: opts.observe, HTTP: opts.Downloader.Client, UserAgent: opts.UserAgent, DownloadProxy: os.Getenv(runtimev1.EnvDownloadProxy), Cache: cache}
	var r dist.Release
	if opts.releases != nil {
		opts.observe(dist.Progress{Phase: "Resolving"})
		r, err = resolveRelease(ctx, &c, opts.releases, cfg, packPlan, d)
		if err != nil {
			return false, fail(agentv1.ReasonInvalidConfig, err)
		}
		if err := checkJava(cfg, r.JavaMajor); err != nil {
			return false, err
		}
		*ri = *r.RuntimeInfo()
		log.Info("selected runtime", "software", ri.Type, "version", ri.Version, "loader", ri.LoaderVersion, "build", ri.Build, "runtime", r.Runtime())
	}
	if srv.ProxyProtocol == runtimev1.ProxyProtocolV2 {
		if err := config.CheckProxyV2(installedSoftware(srv, ri)); err != nil {
			return false, fail(agentv1.ReasonInvalidConfig, err)
		}
	}
	bedrockPlan, err := bedrock.Check(ctx, d, &opts.Downloader, ri.Version, srv.BedrockPacks)
	if err != nil {
		return false, fail(agentv1.ReasonBedrockPackFailed, err)
	}
	defer bedrockPlan.Close()

	if err := bootstrap(ctx, d, srv.Bootstrap, &opts.Downloader, log); err != nil {
		return false, fail(agentv1.ReasonBootstrapFailed, err)
	}
	creates, err := checkSave(d, ri)
	if err != nil {
		return false, err
	}
	if !creates {
		if err := forgetNewWorld(d); err != nil {
			return false, fail(agentv1.ReasonPrepareFailed, err)
		}
	}
	dataVersion, err := world.CheckUpgrade(d.Path, srv.Software.Type, ri.DataVersion)
	if err != nil {
		return false, fail(agentv1.ReasonInvalidConfig, err)
	}
	if err := checkUndatedWorld(d, ri, dataVersion); err != nil {
		return false, fail(agentv1.ReasonInvalidConfig, err)
	}
	if err := checkNativeWorld(d, ri); err != nil {
		return false, fail(agentv1.ReasonInvalidConfig, err)
	}
	if opts.releases != nil {
		installed, err := installRuntime(ctx, &c, opts, r, d, srv.Software.Type)
		if err != nil {
			return false, err
		}
		*ri = *installed
	}
	opts.observe(dist.Progress{Phase: "ApplyingContent"})
	if b := acc.Bedrock; b != nil && b.Allowlist != nil {
		srv.Properties = append(slices.Clone(srv.Properties), runtimev1.Property{Name: "allow-list", Value: strconv.FormatBool(b.Allowlist.Enabled)})
	}
	am := &access.Manager{Dir: d, Resolver: opts.Resolver, Log: log, Pumpkin: ri.Type == runtimev1.SoftwarePumpkin, Names: listsOfNames(ri)}
	bm := &access.BedrockManager{Dir: d, Log: log}
	// The settings below depend on whether the lists were asserted here.
	claim := am.Claim
	if ri.Type == runtimev1.SoftwareBedrock {
		claim = bm.Claim
	}
	if err := claim(acc, identity(opts.Paths.AgentToken, opts.hostname)); err != nil {
		return false, fail(agentv1.ReasonPrepareFailed, err)
	}
	if ri.Type.Native() {
		if err := applyNative(opts, srv, acc, ri, bedrockPlan, d); err != nil {
			return false, err
		}
		if !am.Pumpkin {
			if err := bm.Prepare(acc); err != nil {
				return false, fail(agentv1.ReasonPrepareFailed, err)
			}
			return false, nil
		}
		retry, err := am.Prepare(ctx, acc)
		if err != nil {
			return false, fail(agentv1.ReasonPrepareFailed, err)
		}
		return retry, nil
	}
	// Fetch and verify the pack before writing any game settings.
	// Removing a pack frees its paths for individual addons.
	installed, err := addons.Installed(d)
	if err != nil {
		return false, fail(agentv1.ReasonPrepareFailed, err)
	}
	var asked *modpack.Settings
	if creates {
		if asked, err = newWorldSettings(ctx, packs, srv.Modpack, packPlan, log); err != nil {
			return false, packFailure(err)
		}
	}
	packs.AdoptLibraries(installed)
	if err := packs.Apply(ctx, packPlan); err != nil {
		return false, packFailure(err)
	}
	if err := installWorkingLib(d, ri); err != nil {
		return false, fail(agentv1.ReasonPrepareFailed, err)
	}
	if err := applyJava(ctx, opts, srv, acc, ri, d, asked); err != nil {
		return false, err
	}
	// It reads the mods the server will run, so it comes after the addons.
	if err := packs.AddLibraries(ctx, packPlan, srv.Addons); err != nil {
		return false, packFailure(err)
	}
	d.Thaw()
	retry, err := am.Prepare(ctx, acc)
	if err != nil {
		return false, fail(agentv1.ReasonPrepareFailed, err)
	}
	if err := writeSoftwareMarker(d, srv, ri); err != nil {
		return false, fail(agentv1.ReasonPrepareFailed, err)
	}
	if creates {
		if err := noteNewWorld(d); err != nil {
			return false, fail(agentv1.ReasonPrepareFailed, err)
		}
	}
	return retry, nil
}

// installRuntime installs r. Without a data version in its pin, the world is
// checked against the installed game's.
func installRuntime(ctx context.Context, c *dist.Client, opts Options, r dist.Release, d *datadir.Dir, configured runtimev1.SoftwareType) (*config.RuntimeInfo, error) {
	native := r.Runtime() == "native"
	var installed *config.RuntimeInfo
	var err error
	if !native && r.InstallSHA256 == "" {
		installed, err = c.InstallUpstream(ctx, d, r.Artifact, dist.RuntimeDir, opts.Output)
	} else {
		installed, err = c.Install(ctx, d, r, dist.RuntimeDir, opts.Output)
	}
	if err != nil {
		return nil, fail(agentv1.ReasonPrepareFailed, err)
	}
	if r.DataVersion != 0 && installed.DataVersion != r.DataVersion {
		return nil, fail(agentv1.ReasonInvalidConfig, fmt.Errorf("installed data version %d differs from requested %d", installed.DataVersion, r.DataVersion))
	}
	if r.DataVersion == 0 && !native {
		if _, err := world.CheckUpgrade(d.Path, configured, installed.DataVersion); err != nil {
			return nil, fail(agentv1.ReasonInvalidConfig, err)
		}
	}
	return installed, nil
}

func applyNative(opts Options, srv runtimev1.ServerConfig, acc *runtimev1.Access, ri *config.RuntimeInfo, packs *bedrock.Plan, d *datadir.Dir) error {
	if err := setup.WriteEULA(d); err != nil {
		return fail(agentv1.ReasonPrepareFailed, err)
	}
	if ri.Type == runtimev1.SoftwareBedrock {
		if err := packs.Apply(d, opts.gameDir); err != nil {
			return fail(agentv1.ReasonBedrockPackFailed, err)
		}
		if packs != nil {
			opts.Log.Info("Bedrock packs activated", "packs", len(packs.Packs), "archiveCacheHits", packs.CacheHits)
		}
		if err := setup.Bedrock(d, opts.gameDir, srv); err != nil {
			return fail(agentv1.ReasonPrepareFailed, err)
		}
	} else {
		skipped, err := setup.Pumpkin(d, setup.PumpkinInput{Server: srv, Access: acc, BedrockIP: os.Getenv(runtimev1.EnvBedrockPublicIP)})
		if err != nil {
			return fail(agentv1.ReasonConfigFailed, err)
		}
		if len(skipped) > 0 {
			opts.Log.Warn("ignoring reserved Pumpkin settings", "keys", skipped)
		}
	}
	if err := writeSoftwareMarker(d, srv, ri); err != nil {
		return fail(agentv1.ReasonPrepareFailed, err)
	}
	d.Thaw()
	return nil
}

// installedSoftware is what runs. A prepared image can hold another version
// than the configuration states, and a build it doesn't name.
func installedSoftware(srv runtimev1.ServerConfig, ri *config.RuntimeInfo) runtimev1.Software {
	return runtimev1.Software{Type: cmp.Or(ri.Type, srv.Software.Type), Version: cmp.Or(ri.Version, srv.Software.Version), Build: cmp.Or(ri.Build, srv.Software.Build)}
}

// newWorldSettings returns what the pack asks for in the world the server is
// about to create.
func newWorldSettings(ctx context.Context, packs *modpack.Syncer, spec *runtimev1.Modpack, p *modpack.Plan, log *slog.Logger) (*modpack.Settings, error) {
	s, err := packs.WorldSettings(ctx, spec, p)
	if err != nil || s == nil {
		return new(modpack.Settings), err
	}
	if err := s.Check(); err != nil {
		return nil, err
	}
	if *s != (modpack.Settings{}) {
		log.Info("the modpack suggests settings for the new world", "levelType", s.LevelType, "allowFlight", s.AllowFlight != nil && *s.AllowFlight)
	}
	return s, nil
}

// applyJava writes the settings, addons and managed configs, in this order.
// asked is what the pack asks for in a new world, nil if there is one already.
func applyJava(ctx context.Context, opts Options, srv runtimev1.ServerConfig, acc *runtimev1.Access, ri *config.RuntimeInfo, d *datadir.Dir, asked *modpack.Settings) error {
	log := opts.Log
	if err := setup.WriteEULA(d); err != nil {
		return fail(agentv1.ReasonPrepareFailed, err)
	}
	in := setup.PropertiesInput{
		Server: srv, Access: acc, Version: cmp.Or(srv.Software.Version, ri.Version), WorldExists: asked == nil,
		BrokenNativeTransport: brokenNativeTransport(installedSoftware(srv, ri).Version, ri.JavaMajor),
	}
	if asked != nil {
		in.PackLevelType, in.PackAllowFlight = asked.LevelType, asked.AllowFlight
	}
	res, err := setup.WriteServerProperties(d, in)
	if err != nil {
		return fail(agentv1.ReasonPrepareFailed, err)
	}
	if len(res.Skipped) > 0 {
		log.Warn("ignoring reserved server properties", "keys", res.Skipped)
	}
	if srv.Software.Type.PaperLike() {
		if err := setup.ConfigurePaper(d, installedSoftware(srv, ri).Version, srv.ProxyProtocol == runtimev1.ProxyProtocolV2); err != nil {
			return fail(agentv1.ReasonPrepareFailed, err)
		}
	}
	packOwned, err := modpack.Owns(d)
	if err != nil {
		return fail(agentv1.ReasonPrepareFailed, err)
	}
	syncer := &addons.Syncer{Dir: d, Downloader: opts.Downloader, Log: log, Software: srv.Software.Type, GameVersion: ri.Version, LoaderVersion: ri.LoaderVersion, Owned: packOwned}
	if err := syncer.Sync(ctx, srv.Addons); err != nil {
		return addonFailure(err)
	}
	if len(srv.Configs) > 0 {
		installed, err := installedPaths(d)
		if err != nil {
			return fail(agentv1.ReasonPrepareFailed, err)
		}
		if err := setup.ApplyConfigs(d, srv.Configs, installed); err != nil {
			return fail(agentv1.ReasonConfigFailed, err)
		}
	}
	if ri.Type == runtimev1.SoftwareLeaf {
		if err := setup.ConfigureLeaf(d); err != nil {
			return fail(agentv1.ReasonConfigFailed, err)
		}
	}
	return nil
}

// Config edits would invalidate checksums on the next startup. Pack
// overrides are intentionally editable, unlike indexed files and addons.
func installedPaths(d *datadir.Dir) (func(string) bool, error) {
	files, err := modpack.IndexPaths(d)
	if err != nil {
		return nil, err
	}
	addonFiles, err := addons.InstalledPaths(d)
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for _, p := range append(files, addonFiles...) {
		paths[p] = true
	}
	return func(p string) bool { return paths[p] }, nil
}

type softwareMarker struct {
	Type          runtimev1.SoftwareType `json:"type"`
	Version       string                 `json:"version"`
	LoaderVersion string                 `json:"loaderVersion,omitempty"`
	Build         string                 `json:"build,omitempty"`
}

// writeSoftwareMarker records the software the image runs, so a backup
// of a modded world names its loader even when the loader's own files are
// missing.
func writeSoftwareMarker(d *datadir.Dir, srv runtimev1.ServerConfig, ri *config.RuntimeInfo) error {
	return d.SaveState("software.json", softwareMarker{
		Type:          cmp.Or(ri.Type, srv.Software.Type),
		Version:       cmp.Or(ri.Version, srv.Software.Version),
		LoaderVersion: ri.LoaderVersion, Build: ri.Build,
	})
}

// checkNativeWorld refuses to open a world with an older game than last ran
// it, as CheckUpgrade does for Java. A Bedrock world says itself which games
// can open it. A Pumpkin world doesn't.
func checkNativeWorld(d *datadir.Dir, ri *config.RuntimeInfo) error {
	if ri.Type == runtimev1.SoftwareBedrock {
		return world.CheckBedrockVersion(d.Path, ri.Version)
	}
	if ri.Type != runtimev1.SoftwarePumpkin || !setup.WorldExists(d.Path) {
		return nil
	}
	var last softwareMarker
	if err := d.LoadState("software.json", &last); err != nil {
		return err
	}
	if last.Type == ri.Type && dist.CompareVersions(last.Version, ri.Version) > 0 {
		return fmt.Errorf("Pumpkin %s last ran this world, and %s is older. Restore a matching backup before downgrading", last.Version, ri.Version)
	}
	return nil
}

const bootstrapState = "bootstrap.json"

type bootstrapMarker struct {
	Checksum  string    `json:"checksum"`
	AppliedAt time.Time `json:"appliedAt"`
}

// bootstrap fills an empty data directory from bootstrap.archive, once.
func bootstrap(ctx context.Context, d *datadir.Dir, b *runtimev1.Bootstrap, dl *fetch.Downloader, log *slog.Logger) error {
	dataDir := d.Path
	// Also without a bootstrap: spec.bootstrap may have been removed after
	// a bootstrap was killed.
	if err := backup.ClearInterrupted(dataDir, log); err != nil {
		return err
	}
	if b == nil || b.Archive == nil {
		return nil
	}
	if setup.WorldExists(dataDir) {
		return nil
	}
	var marker bootstrapMarker
	if err := d.LoadState(bootstrapState, &marker); err != nil {
		return err
	}
	if marker.Checksum != "" {
		return nil // applied before; the archive simply had no world
	}
	if err := backup.CheckEmpty(dataDir); err != nil {
		return fmt.Errorf("cannot extract the bootstrap archive: %w", err)
	}
	// Restore requires a positive limit, also on a full volume.
	limit := max(datadir.FreeBytes(dataDir), 1)
	log.Info("bootstrapping the data directory from an archive", "url", fetch.Redact(b.Archive.URL))
	res, err := backup.Restore(ctx, d, agentv1.RestoreRequest{
		URL: b.Archive.URL, Checksum: b.Archive.Checksum, MaxBytes: limit,
	}, dl, log)
	if err != nil {
		return err
	}
	log.Info("bootstrap archive extracted", "dataVersion", res.World.DataVersion, "software", res.World.SoftwareType)
	return d.SaveState(bootstrapState, bootstrapMarker{Checksum: b.Archive.Checksum, AppliedAt: time.Now().UTC()})
}

func packFailure(err error) error {
	if me, ok := errors.AsType[*modpack.Error](err); ok {
		return fail(me.Reason, err)
	}
	return fail(agentv1.ReasonPrepareFailed, err)
}

func addonFailure(err error) error {
	if ae, ok := errors.AsType[*addons.Error](err); ok {
		return fail(ae.Reason, err)
	}
	return fail(agentv1.ReasonAddonDownloadFailed, err)
}
