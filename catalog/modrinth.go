package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/qumine/server/fetch"
)

var (
	versionPage = regexp.MustCompile(`^https://modrinth\.com/(modpack|plugin|mod)/([a-zA-Z0-9_-]+)/version/([a-zA-Z0-9._+-]+)/?$`)
	versionAPI  = regexp.MustCompile(`^https://api\.modrinth\.com/v2/version/([a-zA-Z0-9]+)$`)
	versionFile = regexp.MustCompile(`^https://cdn\.modrinth\.com/data/([a-zA-Z0-9]+)/versions/([a-zA-Z0-9]+)/([^/]+\.(mrpack|jar|zip))$`)
)

type versionFileInfo struct {
	URL     string
	Primary bool
	Hashes  struct{ SHA512 string }
}

// Resolve only a single version. Never search for a release or follow an
// arbitrary download host from version metadata.
func (p Pin) modrinth(ctx context.Context, raw string) (string, string, error) {
	invalid := errors.New("expected an exact Modrinth version page, API URL or versioned CDN file")
	if !publicSource(raw) {
		return "", "", invalid
	}
	var endpoint, id, kind, exactFile string
	if m := versionPage.FindStringSubmatch(raw); m != nil {
		kind, id = m[1], m[3]
		if id == "." || id == ".." || id == "latest" || id == "recommended" {
			return "", "", invalid
		}
		endpoint = "project/" + m[2] + "/version/" + id
	} else if m := versionAPI.FindStringSubmatch(raw); m != nil {
		id = m[1]
		endpoint = "version/" + id
	} else if m := versionFile.FindStringSubmatch(raw); m != nil {
		id, exactFile = m[2], raw
		endpoint = "version/" + id
	} else {
		return "", "", invalid
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	dl := p.Downloader
	if dl.Client == nil {
		dl.Client = &http.Client{Transport: fetch.HTTPClient().Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	var body bytes.Buffer
	if _, err := dl.Fetch(ctx, "https://api.modrinth.com/v2/"+endpoint, &body, 2<<20); err != nil {
		return "", "", errors.New("cannot fetch exact Modrinth version")
	}
	var v struct {
		ID          string
		Project     string `json:"project_id"`
		Number      string `json:"version_number"`
		Environment string
		Games       []string `json:"game_versions"`
		Loaders     []string
		Files       []versionFileInfo
	}
	if json.Unmarshal(body.Bytes(), &v) != nil || v.ID != id && (kind == "" || v.Number != id) {
		return "", "", invalid
	}
	var selected *versionFileInfo
	for i := range v.Files {
		f := &v.Files[i]
		if exactFile != "" && f.URL != exactFile || exactFile == "" && !f.Primary && len(v.Files) > 1 {
			continue
		}
		if selected != nil {
			return "", "", errors.New("ambiguous Modrinth files, supply the exact CDN URL")
		}
		selected = f
	}
	if selected == nil {
		return "", "", errors.New("no unique Modrinth file, supply the exact CDN URL")
	}
	m := versionFile.FindStringSubmatch(selected.URL)
	if m == nil || !publicSource(selected.URL) || m[1] != v.Project || m[2] != v.ID {
		return "", "", invalid
	}
	if kind == "modpack" && m[4] == "jar" || (kind == "plugin" || kind == "mod") && m[4] != "jar" {
		return "", "", invalid
	}
	if v.Environment == "client_only" {
		return "", "", errors.New("release is marked client only on Modrinth")
	}
	if m[4] != "mrpack" {
		sw, err := p.software("." + m[4])
		if err != nil {
			return "", "", err
		}
		compatible := kind != "plugin" && slices.Contains(v.Loaders, strings.ToLower(string(sw.Type)))
		if sw.Type.PaperLike() {
			compatible = kind != "mod" && slices.ContainsFunc(v.Loaders, pluginLoader)
		}
		if !slices.Contains(v.Games, sw.Version) || !compatible {
			return "", "", errors.New("the Modrinth release does not list this game or server family")
		}
	}
	sum, err := fetch.ParseChecksum("sha512:" + selected.Hashes.SHA512)
	if err != nil {
		return "", "", errors.New("missing or invalid Modrinth SHA-512")
	}
	limit := int64(1 << 30)
	if strings.HasSuffix(selected.URL, ".zip") {
		limit = 2 << 30
	}
	name, _, err := dl.FetchFile(ctx, selected.URL, os.TempDir(), sum, limit)
	if err != nil {
		return "", "", errors.New("cannot download or verify Modrinth file")
	}
	return name, selected.URL, nil
}

func pluginLoader(loader string) bool {
	switch loader {
	case "paper", "purpur", "folia", "spigot", "bukkit":
		return true
	}
	return false
}
