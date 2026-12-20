package dist

import (
	"fmt"
	"regexp"
	"runtime"
)

var purpurBuild = regexp.MustCompile(`^[1-9][0-9]{0,15}$`)

// These distributions do not all publish strong checksums through their
// download APIs. Update the artifact and its SHA-256 together at release time.
func pinnedServer(sw Software, version, build string) (*Artifact, error) {
	return pinnedFor(sw, version, build, runtime.GOARCH)
}

func pinnedFor(sw Software, version, build, arch string) (*Artifact, error) {
	a := &Artifact{Software: sw, Version: version, Algorithm: "sha256"}
	switch {
	case sw == Purpur && version == "1.21.11":
		a.JavaMajor = 21
		a.Build = "2568"
		a.URL = "https://api.purpurmc.org/v2/purpur/1.21.11/2568/download"
		a.Digest = "ee199511bf0a970ee8459fe3a351703fec37293f00bc2de1c5cb746c7e4acc34"
	case sw == Purpur && version == "26.3":
		a.JavaMajor = 25
		a.Build = "2662"
		a.URL = "https://api.purpurmc.org/v2/purpur/26.3/2662/download"
		a.Digest = "7de4b76859d6611764c250833d5f658166f8a756440c01a27904d2400cf7a1d3"
	case sw == Pumpkin && version == "26.4":
		a.Build = "0.3.0"
		const url = "https://github.com/Pumpkin-MC/Pumpkin/releases/download/0.3.0%2B26.4-26.70/"
		switch arch {
		case "arm64":
			a.URL = url + "pumpkin-ARM64-Linux"
			a.Digest = "efc452c70f00671ea88db0ebb44d357ed977217578fd5500c4ceb9b56d81f155"
		case "amd64":
			a.URL = url + "pumpkin-X64-Linux"
			a.Digest = "2faa9a85fe88d8d11769e2d9fd470ca16a649e9d96ca4efbc4be7f8ca9751739"
		default:
			return nil, fmt.Errorf("Pumpkin has no Linux binary for %s", arch)
		}
	case sw == Bedrock && version == "1.26.71.1":
		// Download into the customer's private runtime only after EULA acceptance.
		a.URL = "https://www.minecraft.net/bedrockdedicatedserver/bin-linux/bedrock-server-1.26.71.1.zip"
		a.Digest = "dfc2a3ff333d486442b774afac16ea1ef45bdb6f52bdd894add89573fbba2bb6"
	default:
		return nil, fmt.Errorf("no verified %s release for Minecraft %s", sw, version)
	}
	if build != "" && build != a.Build {
		return nil, fmt.Errorf("%s %s: unverified build %q", sw, version, build)
	}
	return a, nil
}
