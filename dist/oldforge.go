package dist

import (
	"context"
	"os"
	"path/filepath"
)

// Forge for 1.5.2 does not use its installer's libraries. It wants them in
// lib/ below the working directory, by these names, and downloads what is
// missing from an address that no longer exists. It checks their SHA-1.
var fmlLibraries = map[string]string{
	"argo-small-3.2.jar":     "net/sourceforge/argo/argo/3.2-small/argo-3.2-small.jar",
	"asm-all-4.1.jar":        "org/ow2/asm/asm-all/4.1/asm-all-4.1.jar",
	"bcprov-jdk15on-148.jar": "org/bouncycastle/bcprov-jdk15on/148/bcprov-jdk15on-148.jar",
	"guava-14.0-rc3.jar":     "com/google/guava/guava/14.0-rc3/guava-14.0-rc3.jar",
	"scala-library.jar":      "org/scala-lang/scala-library/2.10.0-custom/scala-library-2.10.0-custom.jar",
}

// The one file the installer lacks. Prism Launcher keeps the files of the
// address that is gone.
const (
	fmlNames       = "deobfuscation_data_1.5.2.zip"
	fmlNamesURL    = "https://files.prismlauncher.org/fmllibs/" + fmlNames
	fmlNamesSHA256 = "538fcf0fa9c033f0ed81db06852a652de5cac42acc58c6c5aa221ba1f866d1ec"
)

func wantsFMLLibraries(sw Software, game string) bool { return sw == Forge && game == "1.5.2" }

func (c *Client) downloadFMLNames(ctx context.Context, dir string) error {
	lib := filepath.Join(dir, "loader", "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		return err
	}
	return c.fetchVerified(ctx, fmlNamesURL, "sha256", fmlNamesSHA256, filepath.Join(lib, fmlNames), 1<<20)
}

// arrangeFMLLibraries moves the installer's files to where Forge for 1.5.2
// looks for them, and returns the new path of the game's jar.
func arrangeFMLLibraries(loader, game string) (string, error) {
	for name, library := range fmlLibraries {
		if err := os.Rename(filepath.Join(loader, "libraries", filepath.FromSlash(library)), filepath.Join(loader, "lib", name)); err != nil {
			return "", err
		}
	}
	jar := filepath.Join(loader, "minecraft_server.jar")
	return jar, os.Rename(game, jar)
}
