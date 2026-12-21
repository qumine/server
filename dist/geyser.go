package dist

import (
	"context"
	"encoding/hex"
	"errors"
	"path/filepath"
	"regexp"

	"github.com/qumine/server/fetch"
)

// The sidecar gets its own empty working directory and no agent token.
// Exactly one publisher can supply its executable. A managed installation
// may override the release and digest together.
const (
	maxGeyserSize    = 128 << 20
	defaultGeyserURL = "https://download.geysermc.org/v2/projects/geyser/versions/2.12.2/builds/1344/downloads/standalone"
	defaultGeyserSum = "sha256:2de725806af53124e9847458dd70ad9d5fea91b6767b365a7da2a89ee891bb13"
)

var geyserURL = regexp.MustCompile(`^https://download\.geysermc\.org/v2/projects/geyser/versions/[0-9][0-9A-Za-z._+-]{0,63}/builds/[1-9][0-9]{0,9}/downloads/standalone$`)

func geyserSource(src, sum string) (string, fetch.Checksum, error) {
	if src == "" && sum == "" {
		src, sum = defaultGeyserURL, defaultGeyserSum
	}
	c, err := fetch.ParseChecksum(sum)
	if err != nil || c.Algorithm != "sha256" || !geyserURL.MatchString(src) {
		return "", fetch.Checksum{}, errors.New("expected a pinned Geyser Standalone release and SHA-256")
	}
	return src, c, nil
}

// PrepareGeyser verifies the standalone JAR in the sidecar's private scratch directory.
func (c *Client) PrepareGeyser(ctx context.Context, dir, src, checksum string) (string, error) {
	src, sum, err := geyserSource(src, checksum)
	if err != nil {
		return "", err
	}
	jar := filepath.Join(dir, sum.FileName()+".jar")
	if !sum.VerifyFile(jar) {
		if err := c.fetchVerified(ctx, src, sum.Algorithm, hex.EncodeToString(sum.Sum), jar, maxGeyserSize); err != nil {
			return "", err
		}
	}
	return jar, nil
}
