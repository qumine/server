package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/addons"
	"github.com/qumine/server/backup"
	"github.com/qumine/server/bedrock"
	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/modpack"
	"github.com/qumine/server/world"
)

// CheckReport also serves the catalog preview. It never carries private
// launch arguments, request headers or a reference to the data volume.
type CheckReport struct {
	Runtime          *config.RuntimeInfo `json:"runtime"`
	Modpack          *modpack.Plan       `json:"modpack,omitempty"`
	Bedrock          *bedrock.Plan       `json:"bedrock,omitempty"`
	SavedDataVersion int32               `json:"savedDataVersion,omitempty"`
	ModpackChanges   *modpack.Changes    `json:"modpackChanges,omitempty"`
	Fabric           *addons.FabricScan  `json:"fabric,omitempty"`
	WorldChecked     bool                `json:"worldChecked"`
	Source           string              `json:"source"`
	InstallSHA256    string              `json:"installSHA256,omitempty"`
}

func (r *CheckReport) selection() *agentv1.RuntimeSelection {
	rt := r.Runtime
	return &agentv1.RuntimeSelection{Type: string(rt.Type), Version: rt.Version, LoaderVersion: rt.LoaderVersion, Build: rt.Build, JavaMajor: rt.JavaMajor, DataVersion: rt.DataVersion, InstallSHA256: r.InstallSHA256}
}

func inspect(ctx context.Context, paths config.Paths, versions, volume string, dl fetch.Downloader, prepare bool) (*CheckReport, error) {
	cfg, err := config.LoadConfig(paths.Config)
	if err != nil {
		return nil, fail(agentv1.ReasonInvalidConfig, err)
	}
	ri, rs, err := loadImage(cfg, versions, paths.RuntimeInfo, slog.New(slog.DiscardHandler))
	if err != nil {
		return nil, err
	}
	return checkConfig(ctx, cfg, ri, rs, volume, dl, prepare)
}

// Preview evaluates cfg, already validated, against a candidate release.
func Preview(ctx context.Context, cfg *runtimev1.Config, rs dist.Releases, dl fetch.Downloader) (*CheckReport, error) {
	sw := cfg.Server.Software
	return checkConfig(ctx, cfg, &config.RuntimeInfo{Type: sw.Type, Version: sw.Version, LoaderVersion: cfg.Runtime.LoaderVersion}, rs, "", dl, false)
}

func checkConfig(ctx context.Context, cfg *runtimev1.Config, ri *config.RuntimeInfo, rs dist.Releases, volume string, dl fetch.Downloader, prepare bool) (*CheckReport, error) {
	var d *datadir.Dir
	if volume != "" {
		var err error
		if d, err = openSnapshot(volume, cfg.Server); err != nil {
			return nil, fail(agentv1.ReasonInvalidConfig, err)
		}
		defer d.Close()
	}
	s := modpack.Syncer{Downloader: dl}
	addonPath := addons.Owns(cfg.Server.Addons)
	plan, err := s.Check(ctx, cfg.Server.Modpack, packTarget(cfg, ri, rs), addonPath)
	if err != nil {
		return nil, packFailure(err)
	}
	defer plan.Close()
	report := &CheckReport{Runtime: ri, Modpack: plan, WorldChecked: d != nil, Source: "prepared"}
	if rs != nil {
		if err := report.resolve(ctx, cfg, rs, d, dl, prepare); err != nil {
			return nil, err
		}
	}
	if d != nil {
		if _, err := checkSave(d, ri); err != nil {
			return nil, err
		}
		report.SavedDataVersion, err = world.CheckUpgrade(volume, ri.Type, ri.DataVersion)
		if err != nil {
			return nil, fail(agentv1.ReasonInvalidConfig, err)
		}
		if err := checkUndatedWorld(d, ri, report.SavedDataVersion); err != nil {
			return nil, fail(agentv1.ReasonInvalidConfig, err)
		}
		if err := checkNativeWorld(d, ri); err != nil {
			return nil, fail(agentv1.ReasonInvalidConfig, err)
		}
	}
	s.Dir = d
	if ri.Type == runtimev1.SoftwareFabric {
		report.Fabric = new(addons.FabricScan)
	}
	report.ModpackChanges, err = s.Preview(ctx, plan, report.Fabric)
	if err != nil {
		return nil, packFailure(err)
	}
	freed := report.ModpackChanges.FreedPaths(addonPath)
	target := runtimev1.Software{Type: ri.Type, Version: ri.Version, LoaderVersion: ri.LoaderVersion}
	if err := addons.Check(ctx, dl, target, cfg.Server.Addons, d, freed, report.Fabric); err != nil {
		return nil, addonFailure(err)
	}
	if report.Fabric != nil {
		report.Fabric.Finish()
	}
	b, err := bedrock.Check(ctx, d, &dl, ri.Version, cfg.Server.BedrockPacks)
	if err != nil {
		return nil, fail(agentv1.ReasonBedrockPackFailed, err)
	}
	defer b.Close()
	if d != nil && ri.Type == runtimev1.SoftwareBedrock {
		if err := b.CheckWorld(d); err != nil {
			return nil, fail(agentv1.ReasonBedrockPackFailed, err)
		}
	}
	report.Bedrock = b
	return report, nil
}

func openSnapshot(volume string, srv runtimev1.ServerConfig) (*datadir.Dir, error) {
	if err := datadir.CheckStateDir(volume); err != nil {
		return nil, err
	}
	if err := world.CheckPolicy(volume, srv.Software.Type, srv.WorldPolicy); err != nil {
		return nil, err
	}
	return datadir.Open(volume)
}

// resolve selects the release and records its runtime and where it comes from.
// An unpinned Java release has no data version yet: with prepare it is
// installed in this image to pin it, else only the game's version is read.
func (r *CheckReport) resolve(ctx context.Context, cfg *runtimev1.Config, rs dist.Releases, d *datadir.Dir, dl fetch.Downloader, prepare bool) error {
	c := dist.Client{HTTP: dl.Client, UserAgent: dl.UserAgent, DownloadProxy: os.Getenv(runtimev1.EnvDownloadProxy), Cache: fetch.NewCache(os.Getenv(runtimev1.EnvDownloadCache))}
	rel, err := resolveRelease(ctx, &c, rs, cfg, r.Modpack, d)
	if err != nil {
		return fail(agentv1.ReasonInvalidConfig, err)
	}
	if err := checkJava(cfg, rel.JavaMajor); err != nil {
		return err
	}
	unpinned := rel.Runtime() != "native" && rel.InstallSHA256 == ""
	switch {
	case unpinned, rel.ReleaseSHA256 != "":
		r.Source = "upstream"
	case cfg.Runtime.InstallSHA256 != "":
		r.Source = "locked"
	default:
		r.Source = "bundled"
	}
	if unpinned {
		if prepare {
			err = pinInstallation(ctx, &c, cfg, &rel)
		} else if rel.DataVersion, err = c.WorldVersion(ctx, rs, &rel.Artifact); err != nil {
			err = fail(agentv1.ReasonInvalidConfig, err)
		}
		if err != nil {
			return err
		}
		if want := cfg.Runtime.DataVersion; want != 0 && want != rel.DataVersion {
			return fail(agentv1.ReasonInvalidConfig, fmt.Errorf("expected world data version %d, resolved %d", want, rel.DataVersion))
		}
	}
	*r.Runtime = *rel.RuntimeInfo()
	r.InstallSHA256 = rel.InstallSHA256
	return nil
}

// pinInstallation installs r in this disposable image to learn its digest
// and data version.
func pinInstallation(ctx context.Context, c *dist.Client, cfg *runtimev1.Config, r *dist.Release) error {
	if !cfg.Server.EULAAccepted || os.Getenv("QUMINE_RUNTIME") == "" {
		return fail(agentv1.ReasonInvalidConfig, errors.New("preparing a runtime requires EULA acceptance inside a shared runtime image"))
	}
	if err := os.Mkdir(dist.RuntimeDir, 0700); err != nil {
		return err
	}
	defer os.RemoveAll(dist.RuntimeDir)
	installed, sha, err := c.InstallJava(ctx, &r.Artifact, dist.RuntimeDir, io.Discard, os.Stderr)
	if err != nil {
		return fail(agentv1.ReasonPrepareFailed, err)
	}
	r.DataVersion = installed.DataVersion
	if err := r.CheckInfo(installed); err != nil {
		return fail(agentv1.ReasonInvalidConfig, err)
	}
	r.InstallSHA256 = sha
	return nil
}

// CheckJob gives the operator a bounded termination message. No game is launched.
func CheckJob(ctx context.Context, paths config.Paths, versions, volume, termination, userAgent string, prepare bool) int {
	report, err := inspect(ctx, paths, versions, volume, fetch.Downloader{UserAgent: userAgent}, prepare)
	result := agentv1.JobResult{Phase: agentv1.PhaseSucceeded}
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(report)
		if prepare {
			result.Runtime = report.selection()
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		result = agentv1.JobResult{Phase: agentv1.PhaseFailed, Message: err.Error()}
	}
	if err := writeTerminationMessage(termination, string(backup.EncodeResult(result))); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if result.Phase == agentv1.PhaseFailed {
		return 1
	}
	return 0
}
