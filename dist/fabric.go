package dist

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Fabric and Quilt start from Mojang's bundler jar as is: Fabric Loader runs the
// bundler to find the game's class path, and the bundler honours
// -DbundlerRepoDir, so nothing is extracted into the data directory.

type fabricLoaderEntry struct {
	Loader struct {
		Version string `json:"version"`
		Stable  bool   `json:"stable"`
	} `json:"loader"`
}

type fabricProfile struct {
	MainClass string `json:"mainClass"`
	Arguments struct {
		Game []string `json:"game"`
		JVM  []string `json:"jvm"`
	} `json:"arguments"`
	Libraries []struct {
		Name   string `json:"name"`
		URL    string `json:"url"`
		SHA256 string `json:"sha256"`
	} `json:"libraries"`
}

var (
	// loaderVersionRE is the API's RuntimeImage.loaderVersion pattern; it
	// also keeps pins out of URL paths' structure.
	loaderVersionRE = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$`)
	mainClassRE     = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*(\.[A-Za-z_$][A-Za-z0-9_$]*)*$`)
	hex40           = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hex64           = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Fabric and Quilt publish compatible server profiles for the Knot launcher.
// Quilt indicates prereleases with a version suffix instead of a stable bit.
func (c *Client) resolveKnot(ctx context.Context, a *Artifact, pin string) error {
	meta := cmp.Or(c.FabricURL, defaultFabricURL) + "/v2/versions/loader"
	if a.Software == Quilt {
		meta = cmp.Or(c.QuiltURL, defaultQuiltURL) + "/v3/versions/loader"
	}
	game := url.PathEscape(a.Version)
	loader := pin
	if loader == "" {
		var entries []fabricLoaderEntry
		if _, err := c.getJSON(ctx, fmt.Sprintf("%s/%s", meta, game), &entries); err != nil {
			return err
		}
		for _, e := range entries {
			stable := e.Loader.Stable
			if a.Software == Quilt {
				stable = !preRelease(e.Loader.Version)
			}
			if stable && (loader == "" || compareVersions(e.Loader.Version, loader) > 0) {
				loader = e.Loader.Version
			}
		}
		if loader == "" {
			return fmt.Errorf("%s %s has no stable loader; pin one explicitly", a.Software, a.Version)
		}
	}
	if !loaderVersionRE.MatchString(loader) {
		return fmt.Errorf("invalid %s loader version %q", a.Software.TypeName(), loader)
	}
	var p fabricProfile
	if _, err := c.getJSON(ctx, fmt.Sprintf("%s/%s/%s/server/json", meta, game, url.PathEscape(loader)), &p); err != nil {
		return err
	}
	if !mainClassRE.MatchString(p.MainClass) {
		return fmt.Errorf("%s %s loader %s: invalid main class %q", a.Software, a.Version, loader, p.MainClass)
	}
	for _, arg := range append(append([]string{}, p.Arguments.JVM...), p.Arguments.Game...) {
		if !argToken(arg) {
			return fmt.Errorf("%s %s loader %s: unsupported argument %q", a.Software, a.Version, loader, arg)
		}
	}
	if len(p.Libraries) == 0 {
		return fmt.Errorf("%s %s loader %s: the profile lists no libraries", a.Software, a.Version, loader)
	}
	a.LoaderVersion, a.MainClass = loader, p.MainClass
	a.JVMArgs, a.GameArgs = p.Arguments.JVM, p.Arguments.Game
	for _, l := range p.Libraries {
		rel, err := mavenPath(l.Name)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(l.URL, "https://") {
			return fmt.Errorf("library %s: refusing non-https repository %q", l.Name, l.URL)
		}
		lib := Library{Name: l.Name, Path: rel, URL: strings.TrimSuffix(l.URL, "/") + "/" + rel}
		if sha256 := strings.ToLower(l.SHA256); hex64.MatchString(sha256) {
			lib.Algorithm, lib.Digest = "sha256", sha256
		} else if lib.Algorithm, lib.Digest, err = c.sidecar(ctx, lib.URL); err != nil {
			// Intermediary and fabric-loader carry no checksum in the
			// profile: Maven's own checksum files, trusting TLS like
			// Fabric's launcher does.
			return fmt.Errorf("library %s: %w", l.Name, err)
		}
		a.Libraries = append(a.Libraries, lib)
	}
	return nil
}

// sidecar reads Maven's checksum file beside u: .sha256, else .sha1.
func (c *Client) sidecar(ctx context.Context, u string) (algorithm, digest string, err error) {
	var errs []error
	for _, alg := range []struct {
		name string
		re   *regexp.Regexp
	}{{"sha256", hex64}, {"sha1", hex40}} {
		body, err := c.getText(ctx, u+"."+alg.name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		fields := strings.Fields(strings.ToLower(body))
		if len(fields) > 0 && alg.re.MatchString(fields[0]) {
			return alg.name, fields[0], nil
		}
		errs = append(errs, fmt.Errorf("%s.%s: not a checksum", u, alg.name))
	}
	return "", "", fmt.Errorf("no checksum: %w", errors.Join(errs...))
}

func (c *Client) getText(ctx context.Context, u string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", c.userAgent())
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", upstreamError(u, resp.StatusCode)
	}
	return string(body), nil
}

var mavenPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

// mavenPath turns group:artifact:version[:classifier] into the jar's
// repository path.
func mavenPath(name string) (string, error) {
	parts := strings.Split(name, ":")
	if len(parts) < 3 || len(parts) > 4 {
		return "", fmt.Errorf("library %q is not group:artifact:version", name)
	}
	for _, p := range parts {
		if !mavenPart.MatchString(p) || strings.Contains(p, "..") {
			return "", fmt.Errorf("library %q: unsafe name", name)
		}
	}
	group, artifact, version := parts[0], parts[1], parts[2]
	file := artifact + "-" + version
	if len(parts) == 4 {
		file += "-" + parts[3]
	}
	return strings.ReplaceAll(group, ".", "/") + "/" + artifact + "/" + version + "/" + file + ".jar", nil
}

// argToken reports whether s can stand as one line of a Java @argfile
// without quoting.
func argToken(s string) bool {
	return s != "" && !strings.ContainsAny(s, " \t\r\n\"'\\#")
}
