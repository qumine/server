package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
)

const VersionsFile = "charts/server/versions.json"

// Lock records the upstream URLs, digests, world format and complete prepared
// installation digest. Do this when changing a pin, never on every release.
// Each JVM gets one disposable preparation image. No games are started.
func Lock(ctx context.Context, targets []Target, out string, log io.Writer) error {
	releases, err := dist.LoadReleases(out)
	if errors.Is(err, os.ErrNotExist) {
		releases = dist.Releases{}
	} else if err != nil {
		return err
	}
	var c dist.Client
	images := map[string]string{}
	for _, t := range targets {
		key := string(t.Software) + ":" + t.Version
		fmt.Fprintln(log, "Recording", key)
		a, err := c.Resolve(ctx, t.Software, t.Version, t.Build)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		r := dist.Release{Artifact: *a}
		if a.Runtime() != "native" {
			image := images[a.Runtime()]
			if image == "" {
				id, err := docker(ctx, log, "build", "--quiet", "--target", "locker", "--build-arg", "RUNTIME="+a.Runtime(), ".")
				if err != nil {
					return err
				}
				image = strings.TrimSpace(id)
				images[a.Runtime()] = image
			}
			data, err := json.Marshal(a)
			if err != nil {
				return err
			}
			cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-i", "--read-only", "--cap-drop=ALL", "--tmpfs", "/tmp:rw,exec,nosuid,size=1g", image)
			cmd.Stdin, cmd.Stderr = bytes.NewReader(data), log
			result, err := cmd.Output()
			if err != nil {
				return fmt.Errorf("%s preparation: %w", key, err)
			}
			if err := json.Unmarshal(result, &r); err != nil {
				return fmt.Errorf("%s preparation: %w", key, err)
			}
		} else {
			// Native URLs and digests are selected per platform in pinnedServer.
			r.URL, r.Algorithm, r.Digest = "", "", ""
		}
		releases[key] = r
		if _, err := releases.Lookup(t.Software, t.Version); err != nil {
			return err
		}
		data, err := json.MarshalIndent(releases, "", "  ")
		if err != nil {
			return err
		}
		if err := datadir.WriteFileAtomic(out, append(data, '\n'), 0644); err != nil {
			return err
		}
	}
	return nil
}
