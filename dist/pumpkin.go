package dist

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/qumine/server/datadir"
)

const (
	defaultPumpkinURL    = "https://github.com/Pumpkin-MC/Pumpkin/releases/download"
	defaultPumpkinAPIURL = "https://api.github.com/repos/Pumpkin-MC/Pumpkin/releases"

	// pumpkinChecksums is the file of each release with its executables'
	// SHA-256. Its own digest pins the release on every architecture.
	pumpkinChecksums      = "checksums.sha256"
	pumpkinChecksumsCache = "cache/qumine-pumpkin-checksums"
	maxPumpkinChecksums   = 64 << 10
)

// pumpkinTag matches a stable release: its own version, the Java Edition
// game and the Bedrock protocol, such as 0.3.0+26.4-26.70.
var pumpkinTag = regexp.MustCompile(`^([0-9]+\.[0-9]+\.[0-9]+)\+([0-9]+(?:\.[0-9]+)+)-[0-9]+(?:\.[0-9]+)+$`)

// resolvePumpkin finds the release for a game outside the bundled pins: the
// newest stable one, or the one build names by its tag or version.
func (c *Client) resolvePumpkin(ctx context.Context, game, build string) (*Artifact, error) {
	if strings.HasPrefix(game, "1.") {
		return nil, fmt.Errorf("Pumpkin has no stable release for Minecraft %s", game)
	}
	tag := build
	if m := pumpkinTag.FindStringSubmatch(build); m == nil {
		var releases []struct {
			Tag        string `json:"tag_name"`
			Draft      bool   `json:"draft"`
			Prerelease bool   `json:"prerelease"`
		}
		if _, err := c.getJSON(ctx, cmp.Or(c.PumpkinAPIURL, defaultPumpkinAPIURL)+"?per_page=100", &releases); err != nil {
			return nil, err
		}
		tag = ""
		newest := ""
		for _, r := range releases {
			m := pumpkinTag.FindStringSubmatch(r.Tag)
			if m == nil || r.Draft || r.Prerelease || m[2] != game || build != "" && m[1] != build {
				continue
			}
			if tag == "" || CompareVersions(m[1], newest) > 0 {
				tag, newest = r.Tag, m[1]
			}
		}
		if tag == "" {
			return nil, fmt.Errorf("Pumpkin has no stable release for Minecraft %s", strings.TrimSpace(game+" "+build))
		}
	} else if m[2] != game {
		return nil, fmt.Errorf("Pumpkin %s is not for Minecraft %s", build, game)
	}
	sums, err := c.get(ctx, c.pumpkinFile(tag, pumpkinChecksums), maxPumpkinChecksums)
	if err != nil {
		return nil, fmt.Errorf("Pumpkin %s: %w", tag, err)
	}
	sum := sha256.Sum256(sums)
	a := &Artifact{Software: Pumpkin, Version: game, Build: tag, ReleaseSHA256: hex.EncodeToString(sum[:])}
	return a, c.pumpkinExecutable(a, string(sums), runtime.GOARCH)
}

func (c *Client) pumpkinFile(tag, name string) string {
	return cmp.Or(c.PumpkinURL, defaultPumpkinURL) + "/" + url.QueryEscape(tag) + "/" + name
}

// pumpkinExecutable sets a's download to the release's executable for arch,
// as its checksums list it.
func (c *Client) pumpkinExecutable(a *Artifact, sums, arch string) error {
	name := map[string]string{"amd64": "pumpkin-X64-Linux", "arm64": "pumpkin-ARM64-Linux"}[arch]
	if name == "" {
		return fmt.Errorf("Pumpkin has no Linux binary for %s", arch)
	}
	lines := bufio.NewScanner(strings.NewReader(sums))
	for lines.Scan() {
		if f := strings.Fields(lines.Text()); len(f) == 2 && strings.TrimPrefix(f[1], "*") == name && hex64.MatchString(f[0]) {
			a.URL, a.Algorithm, a.Digest = c.pumpkinFile(a.Build, name), "sha256", f[0]
			return nil
		}
	}
	return fmt.Errorf("Pumpkin %s lists no checksum for %s", a.Build, name)
}

// lockedPumpkin completes a release pinned by its checksums alone. They come
// from the volume's cache if it still matches the pin, so a restart needs
// no network.
func (c *Client) lockedPumpkin(ctx context.Context, d *datadir.Dir, r *Release, work string) error {
	if !pumpkinTag.MatchString(r.Build) {
		return fmt.Errorf("invalid Pumpkin release %q", r.Build)
	}
	file := filepath.Join(work, ".checksums")
	cache, err := copyVerified(ctx, d, pumpkinChecksumsCache, file, r.InstallSHA256, sha256.New(), maxPumpkinChecksums)
	if err != nil {
		return err
	}
	if cache != "verified" {
		if err := c.fetchVerified(ctx, c.pumpkinFile(r.Build, pumpkinChecksums), "sha256", r.InstallSHA256, file, maxPumpkinChecksums); err != nil {
			return err
		}
		if err := cacheFile(d, pumpkinChecksumsCache, file); err != nil {
			return err
		}
	}
	sums, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return c.pumpkinExecutable(&r.Artifact, string(sums), runtime.GOARCH)
}
