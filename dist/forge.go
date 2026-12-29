package dist

import (
	"archive/zip"
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/qumine/server/jvm"
)

const (
	defaultForgePromotionsURL = "https://files.minecraftforge.net/net/minecraftforge/forge/promotions_slim.json"
	defaultForgeURL           = "https://maven.minecraftforge.net/net/minecraftforge/forge"

	jarManifest = "META-INF/MANIFEST.MF"
)

// Some Maven versions from Forge for 1.7.10 to 1.10.2 repeat the game after the
// loader. The way of each game's promoted loader comes first.
var forgeSuffixes = map[string][]string{
	"1.7.10": {"-1.7.10", ""},
	"1.8":    {"", "-1.8"},
	"1.8.8":  {"", "-1.8.8"},
	"1.8.9":  {"-1.8.9", ""},
	"1.9":    {"", "-1.9", "-1.9.0"},
	"1.9.4":  {"-1.9.4", ""},
	"1.10":   {"-1.10.0"},
	"1.10.2": {"", "-1.10.0"},
}

var forgeVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+){2,3}$`)

// Forge's Maven version contains the game version. The runtime contract
// records only the loader portion, as used in a Modrinth manifest.
func (c *Client) resolveForge(ctx context.Context, a *Artifact, pin string) error {
	// Earlier versions and 1.5.1 have no installer. 1.7.2 to 1.7.9 don't start
	// on a current Java 8.
	if minor := javaMinor(a.Version); a.Version != "1.5.2" && minor != 6 && CompareVersions(a.Version, "1.7.10") < 0 {
		return fmt.Errorf("Forge for Minecraft %s is not supported", a.Version)
	}
	if pin == "" {
		var releases struct {
			Promos map[string]string `json:"promos"`
		}
		if _, err := c.getJSON(ctx, cmp.Or(c.ForgePromotionsURL, defaultForgePromotionsURL), &releases); err != nil {
			return err
		}
		pin = cmp.Or(releases.Promos[a.Version+"-recommended"], releases.Promos[a.Version+"-latest"])
	}
	if !forgeVersion.MatchString(pin) {
		return fmt.Errorf("no valid Forge loader for Minecraft %s (got %q)", a.Version, pin)
	}
	suffixes, ok := forgeSuffixes[a.Version]
	if !ok {
		suffixes = []string{""}
	}
	var installer, alg, digest string
	var err error
	for _, suffix := range suffixes {
		v := a.Version + "-" + pin + suffix
		installer = fmt.Sprintf("%s/%s/forge-%s-installer.jar", cmp.Or(c.ForgeURL, defaultForgeURL), v, v)
		// Only a definite answer leads to the next name.
		if alg, digest, err = c.sidecar(ctx, installer); err == nil || !errors.Is(err, errAbsent) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("Forge %s for Minecraft %s: installer: %w", pin, a.Version, err)
	}
	a.LoaderVersion = pin
	a.URL, a.Algorithm, a.Digest = installer, alg, digest
	return nil
}

func forgeShim(a *Artifact) string {
	return "forge-" + a.Version + "-" + a.LoaderVersion + "-shim.jar"
}

// Forge's shim looks for libraries relative to the current directory.
// Resolve its class path during installation so it can launch from /data with
// no library copies or links out of the writable world volume.
func forgeArgs(a *Artifact, loader, libs, raw string) (string, int, error) {
	shim := forgeShim(a)
	prefix, ok := strings.CutSuffix(strings.TrimSpace(raw), "-jar "+shim)
	if !ok {
		return "", 0, errors.New("unrecognized Forge launch file")
	}
	z, err := zip.OpenReader(filepath.Join(loader, shim))
	if err != nil {
		return "", 0, err
	}
	defer z.Close()
	list, err := z.Open("bootstrap-shim.list")
	if err != nil {
		return "", 0, err
	}
	defer list.Close()
	var paths []string
	scanner := bufio.NewScanner(list)
	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), "\t")
		if len(fields) != 3 || !hex64.MatchString(fields[0]) || !fs.ValidPath(fields[2]) || !argToken(fields[2]) || strings.Contains(fields[2], ":") {
			return "", 0, errors.New("invalid Forge library entry")
		}
		path := filepath.Join(libs, filepath.FromSlash(fields[2]))
		if err := verifyFile(path, fields[0]); err != nil {
			return "", 0, err
		}
		paths = append(paths, path)
	}
	if err := scanner.Err(); err != nil {
		return "", 0, err
	}
	if len(paths) == 0 {
		return "", 0, errors.New("empty Forge class path")
	}
	args := prefix + "-DlibraryDirectory=" + libs + "\n-cp\n" + strings.Join(paths, ":") + "\nnet.minecraftforge.bootstrap.ForgeBootstrap\n--launchTarget\nforge_server\n"
	return args, len(paths), nil
}

// Through 1.16 Forge installed a top-level executable jar whose manifest
// locates libraries and minecraft_server.<game>.jar beside it.
func (a *Artifact) classicForge() bool {
	n := javaMinor(a.Version)
	return a.Software == Forge && n >= 5 && n <= 16
}

func installClassicForge(ctx context.Context, a *Artifact, dir, java string, stdout, stderr io.Writer) (string, string, error) {
	loader := filepath.Join(dir, "loader")
	installer, err := filepath.Abs(filepath.Join(dir, installerJar))
	if err != nil {
		return "", "", err
	}
	if err := runInstaller(ctx, java, installer, loader, "", stdout, stderr); err != nil {
		return "", "", fmt.Errorf("Forge installer: %w", err)
	}
	game := filepath.Join(loader, "minecraft_server."+a.Version+".jar")
	if err := verifyFile(game, a.GameSHA1); err != nil {
		return "", "", err
	}
	forge, _, err := a.modernForge()
	if err != nil {
		return "", "", err
	}
	launcher := "forge-" + a.Version + "-" + forge + "*.jar"
	if javaMinor(a.Version) < 7 {
		launcher = "minecraftforge-universal-" + a.Version + "-" + a.LoaderVersion + ".jar"
	}
	matches, err := filepath.Glob(filepath.Join(loader, launcher))
	if err != nil || len(matches) != 1 {
		return "", "", fmt.Errorf("expected a single Forge launcher for %s, got %v", a.Version, matches)
	}
	if err := os.Remove(installer); err != nil {
		return "", "", err
	}
	os.Remove(filepath.Join(loader, "installer.jar.log"))
	// The 1.16 installer timestamps every entry of the SRG jar at
	// install time. Forge also loads this jar at run time.
	files, err := filepath.Glob(filepath.Join(loader, "libraries/net/minecraft/server/*/*-srg.jar"))
	if err != nil {
		return "", "", err
	}
	for _, file := range files {
		if err := normalizeJar(file, false); err != nil {
			return "", "", err
		}
	}
	if wantsFMLLibraries(a.Software, a.Version) {
		if game, err = arrangeFMLLibraries(loader, game); err != nil {
			return "", "", err
		}
	}
	return game, matches[0], nil
}

// normalizeForge1171 gives the two jars that the installer of Forge 1.17.1
// makes a fixed order. It writes their entries in another one each time. The
// installers of all other versions don't, and theirs stay as they are: sorting
// them too would change the checksums of installations that servers have pinned.
func normalizeForge1171(libs, module string) error {
	for _, pattern := range []string{"net/minecraft/server/*/*-srg.jar", filepath.Join(module, "*-server.jar")} {
		files, err := filepath.Glob(filepath.Join(libs, pattern))
		if err != nil {
			return err
		}
		if len(files) != 1 {
			return fmt.Errorf("expected a single %s from the Forge installer, got %v", pattern, files)
		}
		if err := normalizeJar(files[0], true); err != nil {
			return err
		}
	}
	return nil
}

// normalizeJar preserves the compressed class bytes and their CRCs. Only the
// zip metadata varies across installations of the same verified Forge release,
// and with sorted also the entries' order. The manifest stays in front, where
// Java's stream reader looks for it.
func normalizeJar(name string, sorted bool) error {
	z, err := zip.OpenReader(name)
	if err != nil {
		return err
	}
	defer z.Close()
	dst, err := os.Create(name + ".tmp")
	if err != nil {
		return err
	}
	defer os.Remove(name + ".tmp")
	w := zip.NewWriter(dst)
	buf := make([]byte, 32<<10)
	files := slices.Clone(z.File)
	if sorted {
		slices.SortStableFunc(files, func(a, b *zip.File) int {
			if front := a.Name == jarManifest; front != (b.Name == jarManifest) {
				if front {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.Name, b.Name)
		})
	}
	for _, file := range files {
		r, err := file.OpenRaw()
		if err != nil {
			dst.Close()
			return err
		}
		h := file.FileHeader
		h.Modified = time.Time{}
		h.ModifiedTime, h.ModifiedDate, h.Extra = 0, 0, nil //nolint:staticcheck // CreateRaw writes the DOS timestamps even when Modified is zero.
		out, err := w.CreateRaw(&h)
		if err != nil {
			dst.Close()
			return err
		}
		if _, err := io.CopyBuffer(out, r, buf); err != nil {
			dst.Close()
			return err
		}
	}
	if err := w.Close(); err != nil {
		dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	return os.Rename(name+".tmp", name)
}

// Forge and NeoForge fetch additional dependencies in a Java subprocess.
// Unlike Go, the JVM needs explicit proxy settings for those HTTPS requests.
// An empty target installs into the working directory on older Forge.
func runInstaller(ctx context.Context, java, installer, dir, target string, stdout, stderr io.Writer) error {
	// Its libraries include old copies of Log4j.
	args := []string{"-javaagent:" + jvm.JndiGuardAgent}
	if raw := cmp.Or(os.Getenv("HTTPS_PROXY"), os.Getenv("https_proxy")); raw != "" {
		if !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		p, err := url.Parse(raw)
		if err != nil || p.Scheme != "http" || p.Hostname() == "" || p.User != nil || (p.Path != "" && p.Path != "/") || p.RawQuery != "" || p.Fragment != "" {
			return errors.New("Forge installers need an HTTP forward proxy without credentials in HTTPS_PROXY")
		}
		host, port := p.Hostname(), cmp.Or(p.Port(), "80")
		args = append(args, "-Dhttps.proxyHost="+host, "-Dhttps.proxyPort="+port, "-Dhttp.proxyHost="+host, "-Dhttp.proxyPort="+port)
		if bypass := cmp.Or(os.Getenv("NO_PROXY"), os.Getenv("no_proxy")); bypass != "" {
			var hosts []string
			for name := range strings.SplitSeq(bypass, ",") {
				name = strings.TrimSpace(name)
				if name == "" {
					continue
				}
				if strings.HasPrefix(name, ".") {
					name = "*" + name
				}
				hosts = append(hosts, name)
			}
			args = append(args, "-Dhttp.nonProxyHosts="+strings.Join(hosts, "|"))
		}
	}
	args = append(args, "-jar", installer, "--installServer")
	if target != "" {
		args = append(args, target)
	}
	cmd := exec.CommandContext(ctx, java, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, stdout, stderr
	return cmd.Run()
}
