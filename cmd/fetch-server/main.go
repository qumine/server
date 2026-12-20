// Command fetch-server prepares Java installations and records their
// contents for catalog lock. It never starts a Minecraft server.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/qumine/server/dist"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: fetch-server resolve|download|prepare|lock [flags]")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	cmd, args := args[0], args[1:]
	var err error
	switch cmd {
	case "lock":
		var r dist.Release
		if err := json.NewDecoder(os.Stdin).Decode(&r.Artifact); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		var c dist.Client
		ri, sum, installErr := c.InstallJava(ctx, &r.Artifact, dist.RuntimeDir, io.Discard, os.Stderr)
		if installErr != nil {
			fmt.Fprintln(os.Stderr, installErr)
			return 1
		}
		r.DataVersion, r.InstallSHA256 = ri.DataVersion, sum
		err = json.NewEncoder(os.Stdout).Encode(r)
	case "resolve", "download":
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		software := fs.String("software", "", "vanilla, paper, purpur, leaf, folia, fabric, quilt, forge, neoforge, bedrock or pumpkin")
		version := fs.String("version", "", "Minecraft version")
		build := fs.String("build", "", "PaperMC or Leaf build number (default: latest STABLE) or loader version (default: Fabric's newest stable, NeoForge's newest that is not a pre-release)")
		out := fs.String("out", "/opt/qumine", "output directory")
		if err := fs.Parse(args); err != nil {
			return flagExit(err)
		}
		err = download(ctx, cmd, *software, *version, *build, *out)
	case "prepare":
		fs := flag.NewFlagSet("prepare", flag.ContinueOnError)
		dir := fs.String("dir", "/opt/qumine", "directory with artifact.json and what download put there")
		java := fs.String("java", "java", "java executable")
		if err := fs.Parse(args); err != nil {
			return flagExit(err)
		}
		err = dist.Prepare(ctx, *dir, *java, os.Stdout, os.Stderr)
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fetch-server:", err)
		return 1
	}
	return 0
}

// flagExit is the exit code flag.ExitOnError would use.
func flagExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

func download(ctx context.Context, cmd, software, version, build, out string) error {
	sw, err := dist.ParseSoftware(software)
	if err != nil {
		return err
	}
	if version == "" {
		return errors.New("--version is required")
	}
	c := &dist.Client{}
	a, err := c.Resolve(ctx, sw, version, build)
	if err != nil {
		return err
	}
	if cmd == "resolve" {
		return json.NewEncoder(os.Stdout).Encode(a)
	}
	return c.Download(ctx, a, out, os.Stdout)
}
