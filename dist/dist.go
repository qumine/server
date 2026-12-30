// Package dist resolves release pins, verifies game downloads and prepares
// Java and native installations for the server agent.
package dist

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/fetch"
)

const (
	defaultManifestURL = "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json"
	defaultLeafURL     = "https://dl.leafmc.one/v3"
	defaultQuiltURL    = "https://meta.quiltmc.org"
	defaultFillURL     = "https://fill.papermc.io/v3"
	defaultFabricURL   = "https://meta.fabricmc.net"
	defaultNeoForgeURL = "https://maven.neoforged.net"
	defaultUserAgent   = "QuMine-Server/1 (https://github.com/qumine/server)"
)

type Software string

const (
	Vanilla  Software = "vanilla"
	Paper    Software = "paper"
	Purpur   Software = "purpur"
	Leaf     Software = "leaf"
	Quilt    Software = "quilt"
	Forge    Software = "forge"
	Bedrock  Software = "bedrock"
	Pumpkin  Software = "pumpkin"
	Folia    Software = "folia"
	Fabric   Software = "fabric"
	NeoForge Software = "neoforge"
)

var softwareTypes = map[Software]runtimev1.SoftwareType{
	Vanilla:  runtimev1.SoftwareVanilla,
	Paper:    runtimev1.SoftwarePaper,
	Purpur:   runtimev1.SoftwarePurpur,
	Leaf:     runtimev1.SoftwareLeaf,
	Quilt:    runtimev1.SoftwareQuilt,
	Forge:    runtimev1.SoftwareForge,
	Bedrock:  runtimev1.SoftwareBedrock,
	Pumpkin:  runtimev1.SoftwarePumpkin,
	Folia:    runtimev1.SoftwareFolia,
	Fabric:   runtimev1.SoftwareFabric,
	NeoForge: runtimev1.SoftwareNeoForge,
}

func ParseSoftware(s string) (Software, error) {
	v := Software(strings.ToLower(s))
	if _, ok := softwareTypes[v]; ok {
		return v, nil
	}
	return "", fmt.Errorf("unknown software %q (vanilla, paper, purpur, leaf, folia, fabric, quilt, forge, neoforge, bedrock, pumpkin)", s)
}

// Type is the API's name for s.
func (s Software) Type() runtimev1.SoftwareType { return softwareTypes[s] }

// IsLoader reports whether s is a mod loader, whose build is a loader
// version.
func (s Software) IsLoader() bool { return s.Type().ModLoader() }

type Artifact struct {
	Software Software `json:"software"`
	Version  string   `json:"version"`
	// Build is the build of a distribution that is not a mod loader.
	Build string `json:"build,omitempty"`
	// LoaderVersion pins Fabric, Quilt, Forge or NeoForge.
	LoaderVersion string `json:"loaderVersion,omitempty"`
	// URL is the game jar, Paperclip, loader installer or native package.
	URL string `json:"url,omitempty"`
	// Algorithm is sha1 for Mojang, sha256 or sha1 for the Forge and
	// NeoForge installers (whichever their Maven serves), else sha256.
	Algorithm string `json:"algorithm,omitempty"`
	Digest    string `json:"digest,omitempty"`
	// JavaMajor selects the runtime image: at least the game's and PaperMC's
	// required version, and at least 17 for the agent's JVM flags. Paper-like
	// servers through 1.16 may use 11. Classic Forge needs exactly 8, or 21 with
	// lwjgl3ify. Zero for native servers.
	JavaMajor int `json:"javaMajor"`
	// The Mojang input used by Paperclip, Forge and NeoForge.
	GameSHA1 string `json:"gameSHA1,omitempty"`
	GameURL  string `json:"gameURL,omitempty"`
	// Fabric's or Quilt's launch: the server profile's main class, JVM and game
	// arguments, and libraries in profile order.
	MainClass string   `json:"mainClass,omitempty"`
	JVMArgs   []string `json:"jvmArgs,omitempty"`
	GameArgs  []string `json:"gameArgs,omitempty"`
	// ReleaseSHA256 is the digest of an unbundled Pumpkin release's checksum
	// file, which pins its executables for every architecture.
	ReleaseSHA256 string    `json:"releaseSHA256,omitempty"`
	Libraries     []Library `json:"libraries,omitempty"`
}

// Library is a loader library: Path is its Maven path under
// loader/libraries.
type Library struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	URL       string `json:"url"`
	Algorithm string `json:"algorithm"`
	Digest    string `json:"digest"`
}

// ErrMetadata separates an unavailable distributor from a known
// incompatibility. A missing release (400, 404 or 410) is a definite answer.
var ErrMetadata = errors.New("upstream metadata unavailable")

// Unverified reports an inconclusive upstream lookup. This is distinct
// from a distributor explicitly reporting that the requested build is absent.
func Unverified(err error) bool {
	if errors.Is(err, ErrMetadata) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	_, ok := errors.AsType[net.Error](err)
	return ok
}

// errAbsent is a definite answer that a file or version doesn't exist.
var errAbsent = errors.New("not found")

func upstreamError(url string, status int) error {
	// Fabric answers 400 for a game it never supported.
	if status == http.StatusNotFound || status == http.StatusGone || status == http.StatusBadRequest {
		return fmt.Errorf("GET %s: HTTP %d: %w", url, status, errAbsent)
	}
	return fmt.Errorf("%w: GET %s: %w", ErrMetadata, url, &fetch.HTTPError{Status: status})
}

// Client queries the distributors' release APIs. The zero value uses the
// public endpoints.
type Client struct {
	HTTP        *http.Client
	ManifestURL string
	// Purpur publishes no strong checksum through its build API. The
	// administrator can supply one for an exact build from the official host.
	PurpurSHA256       string
	FillURL            string
	FabricURL          string // Fabric meta
	NeoForgeURL        string // NeoForge's Maven
	ForgeURL           string // Forge's folder in its Maven
	ForgePromotionsURL string // Forge's recommended and latest loaders
	PumpkinURL         string // Pumpkin's release downloads
	PumpkinAPIURL      string // Pumpkin's list of releases
	UserAgent          string
	DownloadProxy      string         // optional reverse proxy for verified downloads
	Cache              *fetch.Cache   // asked once for a verified download before its own site, without a proxy
	Observe            func(Progress) // synchronous events during Install
	sources            *sourceCache   // per-install verified inputs for an unpinned build
	attempts           int            // per request, 3 if zero
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP == nil {
		return &http.Client{Timeout: 10 * time.Minute, CheckRedirect: fetch.HTTPSRedirectsOnly}
	}
	if c.HTTP.CheckRedirect != nil {
		return c.HTTP
	}
	client := *c.HTTP
	client.CheckRedirect = fetch.HTTPSRedirectsOnly
	return &client
}

func (c *Client) userAgent() string { return cmp.Or(c.UserAgent, defaultUserAgent) }

// retry repeats a request that fails with a temporary error. All attempts
// share the client's timeout, so a hanging service delays a start no longer
// than one request can.
func (c *Client) retry(ctx context.Context, request func(context.Context) error) error {
	if timeout := c.httpClient().Timeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return fetch.Retry(ctx, cmp.Or(c.attempts, 3), func() error { return request(ctx) })
}

// get reads a metadata response of at most limit bytes.
func (c *Client) get(ctx context.Context, url string, limit int64) (body []byte, err error) {
	err = c.retry(ctx, func(ctx context.Context) error {
		body, err = c.getOnce(ctx, url, limit)
		return err
	})
	return body, err
}

func (c *Client) getOnce(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.userAgent())
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, upstreamError(url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%w: GET %s: larger than %d bytes", ErrMetadata, url, limit)
	}
	return body, nil
}

func (c *Client) getJSON(ctx context.Context, url string, v any) ([]byte, error) {
	body, err := c.get(ctx, url, 64<<20)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, v); err != nil {
		return nil, fmt.Errorf("%w: GET %s: %w", ErrMetadata, url, err)
	}
	return body, nil
}

// Resolve finds the artifact. build pins a mod loader's version, or a build
// of any other distribution. Without it Paper, Leaf and Folia use the latest
// STABLE build.
func (c *Client) Resolve(ctx context.Context, sw Software, version, build string) (*Artifact, error) {
	if !runtimev1.ValidPin(version) || build != "" && !runtimev1.ValidPin(build) {
		return nil, fmt.Errorf("invalid game version %q or build %q", version, build)
	}
	if sw == Vanilla && build != "" {
		return nil, errors.New("Vanilla has no build selector")
	}
	if sw == Pumpkin || sw == Bedrock {
		a, err := pinnedServer(sw, version, build)
		if err != nil && sw == Pumpkin {
			return c.resolvePumpkin(ctx, version, build)
		}
		return a, err
	}
	if n := javaMinor(version); n > 0 && n < 8 {
		if _, ok := legacyVersions[version]; !ok {
			return nil, fmt.Errorf("Minecraft %s predates supported version 1.3.1", version)
		}
	}
	vj, err := c.mojangVersion(ctx, version)
	if err != nil {
		return nil, err
	}
	server := vj.Downloads.Server
	if server == nil {
		return nil, fmt.Errorf("version %s has no server download", version)
	}
	switch sw {
	case Purpur:
		return c.resolvePurpur(vj, version, build)
	case Vanilla, Fabric, Quilt, Forge, NeoForge:
	default:
		return c.resolvePaperMC(ctx, vj, sw, version, build)
	}
	a := &Artifact{Software: sw, Version: version, URL: server.URL, Algorithm: "sha1", Digest: server.SHA1,
		// The agent's unified GC log and loader argfiles require a modern JVM.
		JavaMajor: max(17, vj.JavaVersion.MajorVersion)}
	switch sw {
	case Fabric, Quilt:
		return a, c.resolveKnot(ctx, a, build)
	case Forge:
		a.GameURL, a.GameSHA1 = a.URL, a.Digest
		if a.classicForge() {
			a.JavaMajor = 8
			forge, m, err := modernForgeOf(runtimev1.Software{Type: sw.Type(), Version: version, LoaderVersion: build})
			if err != nil {
				return nil, err
			}
			if m != nil {
				if err := c.resolveForge(ctx, a, forge); err != nil {
					return nil, err
				}
				a.JavaMajor, a.LoaderVersion = m.javaMajor, build
				return a, nil
			}
		}
		return a, c.resolveForge(ctx, a, build)
	case NeoForge:
		a.GameURL, a.GameSHA1 = a.URL, a.Digest
		return a, c.resolveNeoForge(ctx, a, build)
	}
	return a, nil
}

// resolvePurpur uses a bundled pin, or an exact build whose SHA-256 the
// administrator supplied.
func (c *Client) resolvePurpur(vj *versionJSON, version, build string) (*Artifact, error) {
	a, err := pinnedServer(Purpur, version, build)
	if err != nil {
		if !purpurBuild.MatchString(build) || !hex64.MatchString(c.PurpurSHA256) {
			return nil, fmt.Errorf("Purpur %s requires an explicit build and buildSHA256 outside the bundled releases", version)
		}
		a = &Artifact{Software: Purpur, Version: version, Build: build, Algorithm: "sha256", Digest: c.PurpurSHA256}
	} else if c.PurpurSHA256 != "" && a.Digest != c.PurpurSHA256 {
		return nil, fmt.Errorf("Purpur %s build %s checksum conflicts with the bundled pin", version, build)
	}
	a.JavaMajor = (runtimev1.Software{Type: runtimev1.SoftwarePurpur, Version: version}).JavaMajor()
	a.URL = fmt.Sprintf("https://api.purpurmc.org/v2/purpur/%s/%s/download", version, a.Build)
	a.GameURL, a.GameSHA1 = vj.Downloads.Server.URL, vj.Downloads.Server.SHA1
	return a, nil
}
