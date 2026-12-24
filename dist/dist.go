// Package dist resolves release pins, verifies game downloads and prepares
// Java and native installations for the server agent.
package dist

import (
	"archive/zip"
	"bufio"
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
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

func ParseSoftware(s string) (Software, error) {
	switch v := Software(strings.ToLower(s)); v {
	case Vanilla, Paper, Purpur, Leaf, Folia, Fabric, Quilt, Forge, NeoForge, Bedrock, Pumpkin:
		return v, nil
	}
	return "", fmt.Errorf("unknown software %q (vanilla, paper, purpur, leaf, folia, fabric, quilt, forge, neoforge, bedrock, pumpkin)", s)
}

// TypeName is the API's SoftwareType.
func (s Software) TypeName() string {
	switch s {
	case Leaf:
		return "Leaf"
	case Quilt:
		return "Quilt"
	case Purpur:
		return "Purpur"
	case Forge:
		return "Forge"
	case Bedrock:
		return "Bedrock"
	case Pumpkin:
		return "Pumpkin"
	case Paper:
		return "Paper"
	case Folia:
		return "Folia"
	case Fabric:
		return "Fabric"
	case NeoForge:
		return "NeoForge"
	}
	return "Vanilla"
}

// IsLoader reports whether s is a mod loader, whose build is a loader
// version.
func (s Software) IsLoader() bool { return s == Fabric || s == Quilt || s == Forge || s == NeoForge }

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
	// JavaMajor is the Java version the game requires: Mojang's
	// javaVersion.majorVersion, raised to PaperMC's minimum if higher.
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

func upstreamError(url string, status int) error {
	err := fmt.Errorf("GET %s: HTTP %d", url, status)
	// Fabric answers 400 for a game it never supported.
	if status == http.StatusNotFound || status == http.StatusGone || status == http.StatusBadRequest {
		return err
	}
	return fmt.Errorf("%w: %v", ErrMetadata, err)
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
	LeafURL            string
	QuiltURL           string
	ForgeURL           string
	ForgePromotionsURL string
	FabricURL          string // Fabric meta
	NeoForgeURL        string // NeoForge's Maven
	PumpkinURL         string // Pumpkin's release downloads
	PumpkinAPIURL      string // Pumpkin's list of releases
	UserAgent          string
	DownloadProxy      string         // optional reverse proxy for verified downloads
	Observe            func(Progress) // synchronous events during Install
	sources            *sourceCache   // per-install verified inputs for an unpinned build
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

func (c *Client) getJSON(ctx context.Context, url string, v any) ([]byte, error) {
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
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, upstreamError(url, resp.StatusCode)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return nil, fmt.Errorf("%w: GET %s: %w", ErrMetadata, url, err)
	}
	return body, nil
}

type manifest struct {
	Versions []struct {
		ID   string `json:"id"`
		URL  string `json:"url"`
		SHA1 string `json:"sha1"`
	} `json:"versions"`
}

type versionJSON struct {
	JavaVersion struct {
		MajorVersion int `json:"majorVersion"`
	} `json:"javaVersion"`
	Downloads struct {
		Server *struct {
			SHA1 string `json:"sha1"`
			URL  string `json:"url"`
		} `json:"server"`
	} `json:"downloads"`
}

// mojangVersion fetches Mojang's version JSON, verified against the
// manifest's SHA-1.
func (c *Client) mojangVersion(ctx context.Context, version string) (*versionJSON, error) {
	var m manifest
	if _, err := c.getJSON(ctx, cmp.Or(c.ManifestURL, defaultManifestURL), &m); err != nil {
		return nil, err
	}
	for _, v := range m.Versions {
		if v.ID != version {
			continue
		}
		var vj versionJSON
		body, err := c.getJSON(ctx, v.URL, &vj)
		if err != nil {
			return nil, err
		}
		sum := sha1.Sum(body)
		if hex.EncodeToString(sum[:]) != v.SHA1 {
			return nil, fmt.Errorf("version JSON of %s: SHA-1 mismatch", version)
		}
		return &vj, nil
	}
	return nil, fmt.Errorf("Mojang's version manifest has no version %q", version)
}

type fillVersion struct {
	Version struct {
		Java struct {
			Version struct {
				Minimum int `json:"minimum"`
			} `json:"version"`
		} `json:"java"`
	} `json:"version"`
}

type fillBuild struct {
	ID        int    `json:"id"`
	Channel   string `json:"channel"`
	Downloads map[string]struct {
		Checksums map[string]string `json:"checksums"`
		URL       string            `json:"url"`
	} `json:"downloads"`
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
		return nil, fmt.Errorf("Minecraft %s predates supported version 1.8", version)
	}
	vj, err := c.mojangVersion(ctx, version)
	if err != nil {
		return nil, err
	}
	a := &Artifact{Software: sw, Version: version, JavaMajor: vj.JavaVersion.MajorVersion}
	switch sw {
	case Purpur:
		a, err = pinnedServer(sw, version, build)
		if err != nil {
			if !purpurBuild.MatchString(build) || !hex64.MatchString(c.PurpurSHA256) {
				return nil, fmt.Errorf("Purpur %s requires an explicit build and buildSHA256 outside the bundled releases", version)
			}
			a = &Artifact{Software: sw, Version: version, Build: build, Algorithm: "sha256", Digest: c.PurpurSHA256,
				JavaMajor: (runtimev1.Software{Type: runtimev1.SoftwarePurpur, Version: version}).JavaMajor(),
				URL:       fmt.Sprintf("https://api.purpurmc.org/v2/purpur/%s/%s/download", version, build)}
		} else if c.PurpurSHA256 != "" && a.Digest != c.PurpurSHA256 {
			return nil, fmt.Errorf("Purpur %s build %s checksum conflicts with the bundled pin", version, build)
		}
		if vj.Downloads.Server == nil {
			return nil, fmt.Errorf("no Mojang server for %s", version)
		}
		a.GameURL, a.GameSHA1 = vj.Downloads.Server.URL, vj.Downloads.Server.SHA1
		return a, nil
	case Vanilla, Fabric, Quilt, Forge, NeoForge:
		// The agent's unified GC log and loader argfiles require a modern JVM.
		a.JavaMajor = max(17, a.JavaMajor)
		if vj.Downloads.Server == nil {
			return nil, fmt.Errorf("version %s has no server download", version)
		}
		a.URL, a.Algorithm, a.Digest = vj.Downloads.Server.URL, "sha1", vj.Downloads.Server.SHA1
		switch sw {
		case Fabric, Quilt:
			return a, c.resolveKnot(ctx, a, build)
		case Forge:
			a.GameURL, a.GameSHA1 = a.URL, a.Digest
			if a.classicForge() {
				a.JavaMajor = 8
			}
			return a, c.resolveForge(ctx, a, build)
		case NeoForge:
			a.GameURL, a.GameSHA1 = a.URL, a.Digest
			return a, c.resolveNeoForge(ctx, a, build)
		}
		return a, nil
	}
	fillURL := cmp.Or(c.FillURL, defaultFillURL)
	if sw == Leaf {
		fillURL = cmp.Or(c.LeafURL, defaultLeafURL)
	}
	var fv fillVersion
	if _, err := c.getJSON(ctx, fmt.Sprintf("%s/projects/%s/versions/%s", fillURL, sw, version), &fv); err != nil {
		return nil, err
	}
	floor := 17
	if n := javaMinor(version); unbundled(version) && n <= 16 {
		floor = 11
	}
	a.JavaMajor = max(floor, a.JavaMajor, fv.Version.Java.Version.Minimum)
	if vj.Downloads.Server != nil {
		a.GameURL, a.GameSHA1 = vj.Downloads.Server.URL, vj.Downloads.Server.SHA1
	}
	var builds []fillBuild
	if _, err := c.getJSON(ctx, fmt.Sprintf("%s/projects/%s/versions/%s/builds", fillURL, sw, version), &builds); err != nil {
		return nil, err
	}
	slices.SortFunc(builds, func(x, y fillBuild) int { return cmp.Compare(y.ID, x.ID) }) // newest first
	var chosen *fillBuild
	for i := range builds {
		b := &builds[i]
		if build != "" {
			if strconv.Itoa(b.ID) == build {
				chosen = b
				break
			}
			continue
		}
		if strings.EqualFold(b.Channel, "STABLE") {
			chosen = b
			break
		}
	}
	if chosen == nil {
		if build != "" {
			return nil, fmt.Errorf("%s %s has no build %s", sw, version, build)
		}
		return nil, fmt.Errorf("%s %s has no STABLE build; pin one explicitly", sw, version)
	}
	dl, ok := chosen.Downloads["server:default"]
	if !ok {
		return nil, fmt.Errorf("%s %s build %d has no server:default download", sw, version, chosen.ID)
	}
	sha := dl.Checksums["sha256"]
	if !hex64.MatchString(sha) {
		return nil, fmt.Errorf("%s %s build %d has no sha256 checksum", sw, version, chosen.ID)
	}
	a.Build, a.URL, a.Algorithm, a.Digest = strconv.Itoa(chosen.ID), dl.URL, "sha256", sha
	return a, nil
}

// artifactFile records the downloaded artifact for Prepare.
const artifactFile = "artifact.json"

// installerJar is the Forge or NeoForge installer's file name in the
// download directory.
const installerJar = "installer.jar"

// libraryDir is where loader libraries go, under the download directory.
const libraryDir = "loader/libraries"

const maxLibrarySize = 64 << 20

// Download verifies the inputs for a Java installation and records the
// artifact for Prepare. Native binaries are only needed at server startup.
func (c *Client) Download(ctx context.Context, a *Artifact, dir string, out io.Writer) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	name := "server.jar"
	if a.Software == NeoForge || a.Software == Forge {
		name = installerJar
	}
	if a.Runtime() == "native" {
		return fmt.Errorf("the native agent installs %s after EULA acceptance", a.Software)
	}
	fmt.Fprintf(out, "downloading %s %s from %s\n", a.Software, a.Version, a.URL)
	if err := c.fetchVerified(ctx, a.URL, a.Algorithm, a.Digest, filepath.Join(dir, name), 1<<30); err != nil {
		return err
	}
	fmt.Fprintf(out, "verified %s %s\n", a.Algorithm, a.Digest)
	if a.GameURL != "" {
		var dest string
		switch {
		case a.classicForge():
			dest = filepath.Join(dir, "loader", "minecraft_server."+a.Version+".jar")
		case a.Software == Forge || a.Software == NeoForge:
			jar := "server-" + a.Version + ".jar"
			if a.Software == Forge {
				jar = "server-" + a.Version + "-bundled.jar"
			}
			dest = filepath.Join(dir, libraryDir, "net/minecraft/server", a.Version, jar)
		default:
			dest = filepath.Join(dir, "bundle", "cache", "mojang_"+a.Version+".jar")
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		if err := c.fetchVerified(ctx, a.GameURL, "sha1", a.GameSHA1, dest, 1<<30); err != nil {
			return err
		}
	}
	if err := c.downloadLogging(ctx, a.Version, dir); err != nil {
		return err
	}
	for _, l := range a.Libraries {
		if !isLocal(l.Path) {
			return fmt.Errorf("unsafe library path %q", l.Path)
		}
		dst := filepath.Join(dir, filepath.FromSlash(libraryDir), filepath.FromSlash(l.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := c.fetchVerified(ctx, l.URL, l.Algorithm, l.Digest, dst, maxLibrarySize); err != nil {
			return fmt.Errorf("library %s: %w", l.Name, err)
		}
		fmt.Fprintf(out, "verified %s (%s)\n", l.Name, l.Algorithm)
	}
	data, _ := json.MarshalIndent(a, "", "  ")
	return os.WriteFile(filepath.Join(dir, artifactFile), data, 0o644)
}

// fetchVerified downloads url to dst, at most limit bytes, and keeps it
// only if its digest matches.
func (c *Client) fetchVerified(ctx context.Context, url, algorithm, digest, dst string, limit int64) (err error) {
	source := "direct"
	if c.DownloadProxy != "" {
		source = "mirror"
	}
	id := algorithm + ":" + digest
	if c.sources != nil {
		hit, err := c.sources.restore(ctx, algorithm, digest, dst, limit)
		if err != nil {
			return err
		}
		if hit {
			return nil
		}
	}
	c.report(Progress{Phase: "Downloading", Source: source, Artifact: id})
	defer func() {
		if err != nil {
			err = fmt.Errorf("%s download of %s: %w", source, id, err)
		}
	}()
	if !strings.HasPrefix(url, "https://") {
		return fmt.Errorf("refusing non-https download %s", url)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", c.userAgent())
	client := c.httpClient()
	if c.DownloadProxy != "" {
		client, err = proxiedRequest(req, client, c.DownloadProxy)
		if err != nil {
			return err
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return upstreamError(url, resp.StatusCode)
	}
	var h hash.Hash
	switch algorithm {
	case "sha1":
		h = sha1.New()
	case "sha256":
		h = sha256.New()
	default:
		return fmt.Errorf("unknown digest algorithm %q", algorithm)
	}
	f, err := os.Create(dst + ".part")
	if err != nil {
		return err
	}
	defer os.Remove(dst + ".part")
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, limit+1))
	if err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("%s: larger than %d bytes", url, limit)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != strings.ToLower(digest) {
		return fmt.Errorf("%s: %s mismatch: want %s, got %s", url, algorithm, digest, got)
	}
	if err := os.Rename(dst+".part", dst); err != nil {
		return err
	}
	if c.sources != nil {
		if err := c.sources.save(algorithm, digest, dst); err != nil {
			return err
		}
	}
	done := Progress{Phase: "Downloading", Verified: true, Bytes: n}
	if c.DownloadProxy != "" {
		done.Mirror = mirrorResult(resp.Header)
	}
	c.report(done)
	return nil
}

// GameVersion is the version.json inside Mojang's server jar.
type GameVersion struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	WorldVersion int32  `json:"world_version"`
	Protocol     int    `json:"protocol_version"`
	JavaVersion  int    `json:"java_version"`
	Stable       bool   `json:"stable"`
}

func ReadGameVersion(jar string) (*GameVersion, error) {
	zr, err := zip.OpenReader(jar)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	f, err := zr.Open("version.json")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", jar, err)
	}
	defer f.Close()
	var gv GameVersion
	if err := json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&gv); err != nil {
		return nil, fmt.Errorf("%s: version.json: %w", jar, err)
	}
	if gv.WorldVersion <= 0 {
		return nil, fmt.Errorf("%s: version.json has no world_version", jar)
	}
	return &gv, nil
}

// ExtractBundle unpacks a Mojang bundler jar (1.18+) into repoDir where
// the bundler would put them with -DbundlerRepoDir, verifying the SHA-256
// it lists.
func ExtractBundle(jar, repoDir string) (int, error) {
	zr, err := zip.OpenReader(jar)
	if err != nil {
		return 0, err
	}
	defer zr.Close()
	n := 0
	for _, sub := range []string{"versions", "libraries"} {
		list, err := zr.Open("META-INF/" + sub + ".list")
		if err != nil {
			return n, fmt.Errorf("%s is not a bundler jar: %w", jar, err)
		}
		sc := bufio.NewScanner(list)
		for sc.Scan() {
			fields := strings.Split(strings.TrimSpace(sc.Text()), "\t")
			if len(fields) != 3 {
				continue
			}
			sum, rel := fields[0], fields[2]
			if !isLocal(rel) {
				list.Close()
				return n, fmt.Errorf("unsafe bundle path %q", rel)
			}
			if err := extractVerified(&zr.Reader, "META-INF/"+sub+"/"+rel, filepath.Join(repoDir, sub, filepath.FromSlash(rel)), sum); err != nil {
				list.Close()
				return n, err
			}
			n++
		}
		list.Close()
		if err := sc.Err(); err != nil {
			return n, err
		}
	}
	return n, nil
}

func isLocal(p string) bool {
	c := path.Clean(p)
	return c == p && !strings.HasPrefix(c, "/") && c != ".." && !strings.HasPrefix(c, "../")
}

func extractVerified(zr *zip.Reader, name, dst, sum string) error {
	f, err := zr.Open(name)
	if err != nil {
		return fmt.Errorf("bundle entry %s: %w", name, err)
	}
	defer f.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), f); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, sum) {
		return fmt.Errorf("bundle entry %s: sha256 mismatch", name)
	}
	return nil
}

// FindMojangJar finds the vanilla jar Paperclip downloaded into its cache.
func FindMojangJar(repoDir string) (string, error) {
	matches, _ := filepath.Glob(filepath.Join(repoDir, "cache", "mojang_*.jar"))
	if len(matches) == 0 {
		return "", errors.New("no cache/mojang_*.jar in the bundle; did Paperclip run?")
	}
	return matches[0], nil
}
