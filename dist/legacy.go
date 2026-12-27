package dist

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Stable releases before 1.14 do not embed version.json. The download is
// still checked against Mojang's manifest. The 1.8 series predates the
// level.dat DataVersion field, so these are ordering IDs for the catalog.
// https://github.com/PrismarineJS/minecraft-data/blob/master/data/pc/common/protocolVersions.json
var legacyVersions = map[string]struct {
	data     int32
	protocol int
}{
	"1.8": {74, 47}, "1.8.1": {80, 47}, "1.8.2": {88, 47}, "1.8.3": {89, 47},
	"1.8.4": {90, 47}, "1.8.5": {91, 47}, "1.8.6": {92, 47}, "1.8.7": {93, 47},
	"1.8.8": {94, 47}, "1.8.9": {95, 47},
	"1.9": {169, 107}, "1.9.1": {175, 108}, "1.9.2": {176, 109}, "1.9.3": {183, 110}, "1.9.4": {184, 110},
	"1.10": {510, 210}, "1.10.1": {511, 210}, "1.10.2": {512, 210},
	"1.11": {819, 315}, "1.11.1": {921, 316}, "1.11.2": {922, 316},
	"1.12": {1139, 335}, "1.12.1": {1241, 338}, "1.12.2": {1343, 340},
	"1.13": {1519, 393}, "1.13.1": {1628, 401}, "1.13.2": {1631, 404},
}

// Only stable 1.x releases have a legacy packaging path.
func javaMinor(game string) int {
	rest, ok := strings.CutPrefix(game, "1.")
	if !ok {
		return 0
	}
	minor, patch, hasPatch := strings.Cut(rest, ".")
	if hasPatch {
		if _, err := strconv.ParseUint(patch, 10, 16); err != nil {
			return 0
		}
	}
	n, _ := strconv.Atoi(minor)
	return n
}

func unbundled(game string) bool {
	minor := javaMinor(game)
	return minor >= 8 && minor < 18
}

// Mojang's logging configurations for the older Java Edition releases.
// https://www.minecraft.net/en-us/article/important-message--security-vulnerability-java-edition
func legacyLogging(sw Software, game string) (url, sha256 string) {
	if queuedConsole(sw, game) {
		return "", ""
	}
	switch n := javaMinor(game); {
	case n >= 8 && n <= 11:
		return "https://launcher.mojang.com/v1/objects/4bb89a97a66f350bc9f73b3ca8509632682aea2e/log4j2_17-111.xml", "c04eb15a3b6b0cc5642a439793c295172491a86da34c176403752fac61bafd72"
	case n >= 12 && n <= 16:
		return "https://launcher.mojang.com/v1/objects/02937d122c86ce73319ef9975b58896fc1b491d1/log4j2_112-116.xml", "29534615b561487bccd3f2ec859b172bc642096cef4f8606754ead7eca5050dd"
	}
	return "", ""
}

// queuedLogging is Mojang's configuration for servers with a queued console.
// It keeps the filter that drops log4j lookups.
//
//go:embed log4j2-queued.xml
var queuedLogging []byte

// queuedConsole reports whether the server prints the log queue
// TerminalConsole itself, as CraftBukkit did through 1.8. With Mojang's
// configuration, which has no such queue, its console stays empty and the
// thread that reads it takes a full CPU.
func queuedConsole(sw Software, game string) bool {
	return sw.Type().PaperLike() && javaMinor(game) == 8
}

func (c *Client) downloadLogging(ctx context.Context, sw Software, game, dir string) error {
	if url, sum := legacyLogging(sw, game); url != "" {
		if err := c.fetchVerified(ctx, url, "sha256", sum, filepath.Join(dir, "log4j2.xml"), 1<<20); err != nil {
			return fmt.Errorf("Minecraft %s logging configuration: %w", game, err)
		}
	}
	return nil
}

func copyJar(path string, src io.Reader) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, src); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
