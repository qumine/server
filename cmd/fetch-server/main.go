// Command fetch-server prepares Java installations and records their
// contents for catalog lock. It never starts a Minecraft server.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/qumine/server/dist"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) != 1 || args[0] != "lock" {
		fmt.Fprintln(os.Stderr, "usage: fetch-server lock < artifact.json")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if err := lock(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "fetch-server:", err)
		return 1
	}
	return 0
}

func lock(ctx context.Context) error {
	var r dist.Release
	if err := json.NewDecoder(os.Stdin).Decode(&r.Artifact); err != nil {
		return err
	}
	var c dist.Client
	ri, sum, err := c.InstallJava(ctx, &r.Artifact, dist.RuntimeDir, io.Discard, os.Stderr)
	if err != nil {
		return err
	}
	r.DataVersion, r.InstallSHA256 = ri.DataVersion, sum
	return json.NewEncoder(os.Stdout).Encode(r)
}
