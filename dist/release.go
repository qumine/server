package dist

import (
	"archive/zip"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/config"
	"github.com/qumine/server/console"
)

// RuntimeDir is private to a single container. The launch files use absolute
// paths so Minecraft can keep its working directory on the persistent volume.
const RuntimeDir = "/tmp/qumine-runtime"

// Release pins the inputs and the installed files. Neither the upstream
// version APIs nor a checksum stored beside a writable cache is trusted at boot.
type Release struct {
	Artifact
	DataVersion   int32  `json:"dataVersion"`
	InstallSHA256 string `json:"installSHA256,omitempty"`
}

type Releases map[string]Release

func LoadReleases(filename string) (Releases, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	var out Releases
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("invalid release manifest: %w", err)
	}
	if out == nil {
		return nil, errors.New("invalid release manifest: expected an object")
	}
	return out, nil
}

func (a Artifact) Runtime() string {
	if a.Software == Bedrock || a.Software == Pumpkin {
		return "native"
	}
	return fmt.Sprintf("java%d", a.JavaMajor)
}

func (rs Releases) Lookup(sw Software, version string) (Release, error) {
	return rs.lookup(sw, version, string(sw)+":"+version)
}

func (rs Releases) lookup(sw Software, version, key string) (Release, error) {
	r, ok := rs[key]
	if !ok || r.Version != version || r.Software != sw {
		return Release{}, fmt.Errorf("%s is not in this release", key)
	}
	if r.Runtime() == "native" {
		if r.JavaMajor != 0 || r.DataVersion != 0 || r.LoaderVersion != "" {
			return Release{}, fmt.Errorf("%s: native runtime has Java metadata", key)
		}
		// The native download is platform specific.
		a, err := pinnedServer(sw, version, r.Build)
		if err != nil {
			return Release{}, err
		}
		r.Artifact = *a
	} else if r.DataVersion < 1 || !hex64.MatchString(r.InstallSHA256) || r.JavaMajor <= 0 || r.Digest == "" || !strings.HasPrefix(r.URL, "https://") || r.Software.IsLoader() != (r.LoaderVersion != "") {
		return Release{}, fmt.Errorf("%s has an incomplete release pin", key)
	}
	return r, nil
}

func (r Release) CheckRuntime(image string) error {
	if image != r.Runtime() {
		return fmt.Errorf("%s %s requires the %s image, got %s", r.Software, r.Version, r.Runtime(), image)
	}
	if r.Software == Bedrock && runtime.GOARCH != "amd64" {
		return errors.New("Bedrock Dedicated Server requires linux/amd64")
	}
	return nil
}

func (c *Client) prepareJava(ctx context.Context, a *Artifact, dir string, log io.Writer) (*config.RuntimeInfo, error) {
	if err := c.Download(ctx, a, dir, log); err != nil {
		return nil, err
	}
	c.report(Progress{Phase: "Installing"})
	// A Forge installer can print tens of thousands of class names. Keep
	// the end for diagnostics without filling every server's log on install.
	tail := console.NewBuffer(16)
	fmt.Fprintf(log, "preparing %s %s for Java %d\n", a.Software, a.Version, a.JavaMajor)
	if err := Prepare(ctx, dir, "java", tail, tail); err != nil {
		fmt.Fprintln(log, strings.Join(tail.Tail(16), "\n"))
		return nil, err
	}
	if err := os.Remove(filepath.Join(dir, artifactFile)); err != nil {
		return nil, err
	}
	return config.LoadRuntimeInfo(filepath.Join(dir, "runtime.json"))
}

// InstallJava runs only on a cache miss or when recording a new pin.
// The archive uses sorted names, fixed headers and no compression. The jars
// are already compressed. Include launch files and all installer dependencies.
func (c *Client) InstallJava(ctx context.Context, a *Artifact, dir string, dst, log io.Writer) (*config.RuntimeInfo, string, error) {
	ri, err := c.prepareJava(ctx, a, dir, log)
	if err != nil {
		return nil, "", err
	}
	h := sha256.New()
	z := zip.NewWriter(io.MultiWriter(dst, h))
	buf := make([]byte, 32<<10)
	root := os.DirFS(dir)
	err = fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("not a regular runtime file: %s", name)
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		w, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			return err
		}
		_, err = io.CopyBuffer(w, struct{ io.Reader }{f}, buf)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	if err := z.Close(); err != nil {
		return nil, "", err
	}
	return ri, hex.EncodeToString(h.Sum(nil)), nil
}

func (r Release) RuntimeInfo() *config.RuntimeInfo {
	return &config.RuntimeInfo{Type: runtimev1.SoftwareType(r.Software.TypeName()), Version: r.Version, Build: r.Build, LoaderVersion: r.LoaderVersion, JavaMajor: r.JavaMajor, DataVersion: r.DataVersion}
}

// A valid package must still match the metadata the operator uses to
// decide world compatibility, even if only the catalog entry changed.
func (r Release) CheckInfo(ri *config.RuntimeInfo) error {
	if string(ri.Type) != r.Software.TypeName() || ri.Version != r.Version || ri.JavaMajor != r.JavaMajor ||
		ri.DataVersion != r.DataVersion || ri.LoaderVersion != r.LoaderVersion || ri.Build != r.Build {
		return fmt.Errorf("%s %s installation metadata differs from the pin", r.Software, r.Version)
	}
	return nil
}

// Selection identifies the upstream build of a game or loader.
func (a Artifact) Selection() string { return cmp.Or(a.LoaderVersion, a.Build) }

// Find keeps a malformed bundled pin distinct from an unlisted version.
// For multiple locked builds, use the unqualified key as the default.
func (rs Releases) Find(sw Software, game, pin string) (Release, bool, error) {
	key := string(sw) + ":" + game
	if pin != "" {
		if _, ok := rs[key+"@"+pin]; ok {
			key += "@" + pin
		}
	}
	if _, ok := rs[key]; !ok {
		return Release{}, false, nil
	}
	r, err := rs.lookup(sw, game, key)
	if err != nil {
		return Release{}, false, err
	}
	if pin != "" && r.Selection() != pin {
		if strings.Contains(key, "@") {
			return Release{}, false, fmt.Errorf("manifest selector mismatch for %s", key)
		}
		return Release{}, false, nil
	}
	return r, true, nil
}

// WorldVersion reads the verified game metadata for a preflight without
// launching an installer. A release for the same game already pins it.
func (c *Client) WorldVersion(ctx context.Context, rs Releases, a *Artifact) (int32, error) {
	if legacy, ok := legacyVersions[a.Version]; ok {
		return legacy.data, nil
	}
	var known int32
	for _, pin := range rs {
		if pin.Version == a.Version && pin.DataVersion > 0 {
			if known > 0 && known != pin.DataVersion {
				return 0, fmt.Errorf("conflicting world versions for %s", a.Version)
			}
			known = pin.DataVersion
		}
	}
	if known > 0 {
		return known, nil
	}
	dir, err := os.MkdirTemp("", "qumine-version-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	jar := filepath.Join(dir, "server.jar")
	origin, digest := a.GameURL, a.GameSHA1
	if origin == "" && a.Algorithm == "sha1" {
		origin, digest = a.URL, a.Digest
	}
	if origin == "" || !hex40.MatchString(digest) {
		return 0, fmt.Errorf("missing Mojang game metadata for %s", a.Version)
	}
	if err := c.fetchVerified(ctx, origin, "sha1", digest, jar, 1<<30); err != nil {
		return 0, err
	}
	v, err := ReadGameVersion(jar)
	if err != nil {
		return 0, err
	}
	if v.ID != a.Version && v.Name != a.Version {
		return 0, fmt.Errorf("server jar is version %q, expected %q", v.ID, a.Version)
	}
	return v.WorldVersion, nil
}
