package dist

import (
	"context"
	"encoding/hex"
	"path/filepath"

	"github.com/qumine/server/fetch"
)

// BlueMap's command line renderer needs Java 25.
const (
	maxBlueMapSize = 64 << 20
	blueMapURL     = "https://github.com/BlueMap-Minecraft/BlueMap/releases/download/v5.31/bluemap-5.31-cli.jar"
	blueMapSum     = "sha256:e9aae0fbd58ab739e1e4e1f3f80fd26034d49ea5e807eddf5626cbe14651fa67"
)

// PrepareBlueMap verifies the pinned JAR in the sidecar's private scratch directory.
func (c *Client) PrepareBlueMap(ctx context.Context, dir string) (string, error) {
	sum, err := fetch.ParseChecksum(blueMapSum)
	if err != nil {
		return "", err
	}
	jar := filepath.Join(dir, sum.FileName()+".jar")
	if !sum.VerifyFile(jar) {
		if err := c.fetchVerified(ctx, blueMapURL, sum.Algorithm, hex.EncodeToString(sum.Sum), jar, maxBlueMapSize); err != nil {
			return "", err
		}
	}
	return jar, nil
}
