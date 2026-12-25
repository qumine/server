package catalog

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"sigs.k8s.io/yaml"

	"github.com/qumine/server/agent"
	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/config"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/modpack"
)

// Preview reads exported ConfigMaps or plain runtime configurations. It
// never needs Kubernetes credentials, a writable game directory or Java.
type Preview struct {
	Versions   string
	Catalog    string
	JSON       bool
	Downloader fetch.Downloader
}

type input struct {
	runtimev1.Config
	Name     string                           `json:"name,omitempty"`
	Metadata struct{ Name, Namespace string } `json:"metadata"`
	Data     map[string]string                `json:"data,omitempty"`
	Items    []input                          `json:"items,omitempty"`
}

type result struct {
	Name     string            `json:"name"`
	Status   string            `json:"status"`
	Current  runtimev1.Runtime `json:"current"`
	Proposed runtimev1.Runtime `json:"proposed"`
	Source   string            `json:"source,omitempty"`
	Reason   string            `json:"reason,omitempty"`
}

func inputs(filename string) ([]input, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	raw, err := yaml.YAMLToJSON(data)
	if err != nil {
		return nil, err
	}
	var list []input
	if len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, err
		}
	} else {
		var one input
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil, err
		}
		if one.Items != nil {
			list = one.Items
		} else {
			list = []input{one}
		}
	}
	for i := range list {
		item := &list[i]
		if item.Data != nil {
			body, ok := item.Data["config.json"]
			if !ok {
				return nil, fmt.Errorf("%s does not contain config.json", item.Metadata.Name)
			}
			if err := json.Unmarshal([]byte(body), &item.Config); err != nil {
				return nil, err
			}
		}
		if item.Name == "" {
			item.Name = strings.TrimPrefix(item.Metadata.Namespace+"/"+item.Metadata.Name, "/")
		}
		if item.Name == "" {
			item.Name = fmt.Sprintf("%s[%d]", filepath.Base(filename), i)
		}
	}
	return list, nil
}

// candidate sets cfg's runtime to what the Operator would select from the
// catalog. It reports whether that is the running image and pins, which cfg
// then keeps: a server stays on software that was deprecated or removed as
// long as its selection does not change.
func (cat *catalogFile) candidate(cfg *runtimev1.Config) (kept bool, err error) {
	sw, old := cfg.Server.Software, cfg.Runtime
	rt := runtimev1.Runtime{Type: sw.Type, Version: sw.Version, Resolve: sw.Type != runtimev1.SoftwareBedrock}
	if cat == nil {
		cfg.Runtime = rt
		return false, nil
	}
	if !runtimev1.ValidPin(sw.Version) {
		return false, errors.New("select an exact game version")
	}
	same := old.Type == sw.Type && old.Version == sw.Version &&
		(sw.Build == "" || sw.Build == old.Build) && (sw.LoaderVersion == "" || sw.LoaderVersion == old.LoaderVersion)
	family, native, deprecated := false, "", false
	for _, e := range cat.Spec.Images {
		if e.Type != string(sw.Type) {
			continue
		}
		if !e.Deprecated {
			family, native = true, e.Image
		}
		if e.Version != sw.Version {
			continue
		}
		if e.Deprecated && !same {
			return false, fmt.Errorf("%s %s has been deprecated", sw.Type, sw.Version)
		}
		deprecated = e.Deprecated
		rt.Image, rt.LoaderVersion, rt.DataVersion = e.Image, e.LoaderVersion, e.DataVersion
	}
	rt.Resolve = false
	override := sw.Build != "" || sw.LoaderVersion != "" && sw.LoaderVersion != rt.LoaderVersion
	custom := override || cfg.Server.Modpack != nil
	// A deprecated version is never resolved anew. A removed one is only if a
	// check pinned it before, which needs a current image.
	keep := deprecated && (custom || rt.Image == old.Image && rt.LoaderVersion == old.LoaderVersion) ||
		same && rt.Image == "" && old.InstallSHA256 == ""
	if family && !keep && !sw.Type.Native() && (rt.Image == "" || custom) {
		for _, j := range cat.Spec.JavaRuntimes {
			if j.JavaMajor == sw.JavaMajor() {
				rt.Image, rt.Resolve = j.Image, true
				break
			}
		}
	}
	// Every Pumpkin release runs in the one native image.
	if sw.Type == runtimev1.SoftwarePumpkin && !keep && rt.Image == "" && len(cat.Spec.JavaRuntimes) > 0 {
		rt.Image, rt.Resolve = native, native != ""
	}
	if keep || same && rt.Image == "" {
		return old.Image != "" && !old.Resolve, nil
	}
	if rt.Image == "" {
		return false, fmt.Errorf("catalog has no eligible image for %s %s", sw.Type, sw.Version)
	}
	if !rt.Resolve && override {
		return false, errors.New("catalog does not allow this build or loader override")
	}
	cfg.Runtime = rt
	return false, nil
}

func classify(err error) string {
	if dist.Unverified(err) {
		return "unverified"
	}
	if e, ok := errors.AsType[*fetch.HTTPError](err); ok && e.Status != 404 && e.Status != 410 {
		return "unverified"
	}
	// A pack that is itself cut short fails to unpack with an interrupted
	// download's error, but trying again cannot help.
	if e, ok := errors.AsType[*modpack.Error](err); ok && e.Reason == agentv1.ReasonModpackInvalid {
		return "blocked"
	}
	if fetch.Temporary(err) {
		return "unverified"
	}
	return "blocked"
}

type checks map[[sha256.Size]byte]result

// Check the local policy and world for each server. Only the provider
// checks can be shared by otherwise different servers using the same pins.
func (cache checks) preview(ctx context.Context, in input, cat *catalogFile, rs dist.Releases, dl fetch.Downloader) result {
	old, sw := in.Runtime, in.Server.Software
	row := result{Name: in.Name, Current: old, Status: "blocked", Proposed: runtimev1.Runtime{Type: sw.Type, Version: sw.Version, LoaderVersion: sw.LoaderVersion, Build: sw.Build}}
	if !sw.Type.CanOpen(old.Type) {
		row.Reason = fmt.Sprintf("world saved by %s cannot move to %s", old.Type, sw.Type)
		return row
	}
	kept, err := cat.candidate(&in.Config)
	if err != nil {
		row.Reason = err.Error()
		return row
	}
	if err := config.Validate(&in.Config); err != nil {
		row.Reason = err.Error()
		return row
	}
	// Exclude access, MOTD, memory sizing and other unrelated settings.
	// Keep pack URLs and checksums, loader constraints and addon conflicts.
	sel := runtimev1.Config{Runtime: in.Runtime, Server: runtimev1.ServerConfig{
		Software: sw, Modpack: in.Server.Modpack, BedrockPacks: in.Server.BedrockPacks, Addons: in.Server.Addons,
		JVM: runtimev1.JVM{GarbageCollector: in.Server.JVM.GarbageCollector},
	}}
	data, _ := json.Marshal(sel)
	key := sha256.Sum256(data)
	if cached, ok := cache[key]; ok {
		row = cached
		row.Name, row.Current = in.Name, old
	} else {
		if kept {
			// The running image has its own pins, which this release may have
			// dropped. With a digest the check takes the runtime as given.
			in.Runtime.InstallSHA256 = cmp.Or(old.InstallSHA256, strings.Repeat("0", sha256.Size*2))
		}
		report, err := agent.Preview(ctx, &in.Config, rs, dl)
		if err != nil {
			row.Status, row.Reason = classify(err), err.Error()
		} else {
			r := report.Runtime
			row.Status, row.Source = "compatible", report.Source
			row.Proposed = runtimev1.Runtime{Type: r.Type, Version: r.Version, LoaderVersion: r.LoaderVersion, Build: r.Build,
				DataVersion: r.DataVersion, Image: in.Runtime.Image, InstallSHA256: report.InstallSHA256}
			if kept {
				row.Proposed = old
			}
		}
		cache[key] = row
	}
	if row.Status == "compatible" && old.DataVersion > row.Proposed.DataVersion {
		row.Status = "blocked"
		row.Reason = fmt.Sprintf("world data version %d exceeds the proposed %d", old.DataVersion, row.Proposed.DataVersion)
	}
	return row
}

func describe(rt runtimev1.Runtime) string {
	if rt.Type == "" {
		return "-"
	}
	s := string(rt.Type) + " " + rt.Version
	if rt.LoaderVersion != "" {
		s += "@" + rt.LoaderVersion
	}
	if rt.Build != "" {
		s += "#" + rt.Build
	}
	return s
}

func (p Preview) Run(ctx context.Context, files []string, out io.Writer) error {
	rs, err := dist.LoadReleases(p.Versions)
	if err != nil {
		return err
	}
	var cat *catalogFile
	if p.Catalog != "" {
		if _, err := os.Stat(p.Catalog); err != nil {
			return err
		}
		cat, err = loadCatalog(p.Catalog, "")
		if err != nil {
			return err
		}
		if cat.Kind != "MinecraftRuntimeCatalog" || len(cat.Spec.Images) == 0 {
			return errors.New("expected a populated MinecraftRuntimeCatalog")
		}
	}
	cache := checks{}
	var rows []result
	failed := 0
	for _, file := range files {
		list, err := inputs(file)
		if err != nil {
			return fmt.Errorf("reading %s: %w", file, err)
		}
		for _, in := range list {
			if err := ctx.Err(); err != nil {
				return err
			}
			row := cache.preview(ctx, in, cat, rs, p.Downloader)
			if row.Status != "compatible" {
				failed++
			}
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return errors.New("provide one or more exported configurations")
	}
	if p.JSON {
		if err := json.NewEncoder(out).Encode(rows); err != nil {
			return err
		}
	} else {
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "SERVER\tSTATUS\tCURRENT\tPROPOSED\tSOURCE\tREASON")
		for _, r := range rows {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Name, r.Status, describe(r.Current), describe(r.Proposed), r.Source, strings.ReplaceAll(r.Reason, "\n", " "))
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d selections blocked or unverified", failed, len(rows))
	}
	return nil
}
