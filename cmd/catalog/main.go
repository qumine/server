// Command catalog builds runtime images, pushes them and writes the
// MinecraftRuntimeCatalog that publishes them, pinned by registry digest
// (see docs/development.md).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/qumine/server/catalog"
	"github.com/qumine/server/dist"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) < 1 {
		usage()
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Hour)
	defer cancel()
	var err error
	switch args[0] {
	case "pin":
		fs := flag.NewFlagSet("pin", flag.ContinueOnError)
		var opts catalog.Pin
		fs.StringVar(&opts.URL, "url", "", "public HTTPS source for the local file")
		fs.StringVar(&opts.Claim, "claim", "", "separate import claim for a local server ZIP")
		fs.StringVar(&opts.Target, "target", "", "server ZIP or JAR target, e.g. fabric:1.21.1@0.20.1 or paper:26.3")
		fs.StringVar(&opts.Name, "name", "", "installed addon name without .jar")
		if err := fs.Parse(args[1:]); err != nil {
			return flagExit(err)
		}
		opts.Downloader.UserAgent = "QuMine-Catalog/" + gitVersion() + " (https://github.com/qumine/server)"
		err = opts.Run(ctx, fs.Args(), os.Stdout)
	case "preview":
		fs := flag.NewFlagSet("preview", flag.ContinueOnError)
		opts := catalog.Preview{}
		fs.StringVar(&opts.Versions, "versions", catalog.VersionsFile, "candidate release manifest")
		fs.StringVar(&opts.Catalog, "catalog", "", "optional candidate MinecraftRuntimeCatalog YAML")
		fs.BoolVar(&opts.JSON, "json", false, "write structured results")
		if err := fs.Parse(args[1:]); err != nil {
			return flagExit(err)
		}
		opts.Downloader.UserAgent = "QuMine-Catalog/" + gitVersion() + " (https://github.com/qumine/server)"
		err = opts.Run(ctx, fs.Args(), os.Stdout)
	case "resolve":
		err = resolve(ctx, &dist.Client{}, args[1:])
	case "lock":
		fs := flag.NewFlagSet("lock", flag.ContinueOnError)
		out := fs.String("out", catalog.VersionsFile, "verified game manifest")
		if err := fs.Parse(args[1:]); err != nil {
			return flagExit(err)
		}
		var ts []catalog.Target
		if ts, err = catalog.ParseTargets(fs.Args()); err == nil {
			err = catalog.Lock(ctx, ts, *out, os.Stderr)
		}
	case "build":
		opts := catalog.Options{Stdout: os.Stdout, Stderr: os.Stderr}
		fs := flag.NewFlagSet("build", flag.ContinueOnError)
		fs.BoolVar(&opts.Upstream, "upstream", true, "allow the published Java images to resolve additional games and exact loaders for the offered software families")
		fs.StringVar(&opts.Registry, "registry", "", "registry and repository prefix, e.g. registry.example.com/qumine (required)")
		fs.StringVar(&opts.Repository, "repository", "server", "image repository under the registry prefix")
		fs.StringVar(&opts.Out, "out", "catalog.yaml", "catalog file to write (merged if it exists)")
		fs.StringVar(&opts.Name, "name", "default", "metadata.name of the catalog")
		fs.StringVar(&opts.Context, "context", ".", "docker build context (the repository root)")
		fs.StringVar(&opts.Dockerfile, "file", "", "Dockerfile (default <context>/Dockerfile)")
		fs.StringVar(&opts.Platform, "platform", "", "build for these platforms with buildx and push directly (e.g. linux/amd64,linux/arm64)")
		fs.StringVar(&opts.AgentVersion, "agent-version", gitVersion(), "agent version baked into the images")
		fs.StringVar(&opts.ReleaseVersion, "release-version", "", "tag images for the matching Helm chart release (MAJOR.MINOR.PATCH)")
		if err := fs.Parse(args[1:]); err != nil {
			return flagExit(err)
		}
		err = build(ctx, opts, fs.Args())
	default:
		usage()
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "catalog:", err)
		return 1
	}
	return 0
}

func flagExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  catalog pin [--url URL | --claim PVC] [--target software:version[@loader]] [--name addon] <file | Modrinth-version-URL>
  catalog preview [--versions file] [--catalog catalog.yaml] [--json] config.json ...
  catalog lock [--out charts/server/versions.json] <software>:<version>[@build] ...
  catalog resolve <software>:<version>[@build] ...
  catalog build --registry <registry/repo> [--out file] [--name catalog] [--context dir] [--platform p] [--release-version x.y.z] <software>:<version>[@build] ...

software is vanilla, paper, purpur, leaf, folia, fabric, quilt, forge, neoforge, bedrock or pumpkin.
Pin builds and loaders with @ (paper:26.3@277, fabric:26.4@0.20.1).
Use lock to record verified game inputs. Only build publishes images.`)
}

func resolve(ctx context.Context, c *dist.Client, args []string) error {
	targets, err := catalog.ParseTargets(args)
	if err != nil {
		return err
	}
	for _, t := range targets {
		a, err := c.Resolve(ctx, t.Software, t.Version, t.Build)
		if err != nil {
			return err
		}
		fmt.Printf("%s %s build=%q loader=%q runtime=%s %s:%s\n", t.Software, t.Version, a.Build, a.LoaderVersion, a.Runtime(), a.Algorithm, a.Digest)
	}
	return nil
}

func build(ctx context.Context, opts catalog.Options, args []string) error {
	if opts.Registry == "" {
		return errors.New("--registry is required")
	}
	targets, err := catalog.ParseTargets(args)
	if err != nil {
		return err
	}
	return catalog.Build(ctx, opts, targets)
}

func gitVersion() string {
	out, err := exec.Command("git", "describe", "--tags", "--always", "--dirty").Output()
	if err != nil {
		return "dev"
	}
	return strings.TrimSpace(string(out))
}
