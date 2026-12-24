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
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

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
