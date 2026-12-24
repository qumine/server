package dist

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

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

// resolvePaperMC picks a build from PaperMC's Fill API, which Leaf serves too.
func (c *Client) resolvePaperMC(ctx context.Context, vj *versionJSON, sw Software, version, build string) (*Artifact, error) {
	fillURL := cmp.Or(c.FillURL, defaultFillURL)
	if sw == Leaf {
		fillURL = cmp.Or(c.LeafURL, defaultLeafURL)
	}
	var fv fillVersion
	if _, err := c.getJSON(ctx, fmt.Sprintf("%s/projects/%s/versions/%s", fillURL, sw, version), &fv); err != nil {
		return nil, err
	}
	var builds []fillBuild
	if _, err := c.getJSON(ctx, fmt.Sprintf("%s/projects/%s/versions/%s/builds", fillURL, sw, version), &builds); err != nil {
		return nil, err
	}
	chosen := chooseBuild(builds, build)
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
	floor := 17
	if unbundled(version) && javaMinor(version) <= 16 {
		floor = 11
	}
	a := &Artifact{Software: sw, Version: version, Build: strconv.Itoa(chosen.ID), URL: dl.URL, Algorithm: "sha256", Digest: sha,
		JavaMajor: max(floor, vj.JavaVersion.MajorVersion, fv.Version.Java.Version.Minimum)}
	if server := vj.Downloads.Server; server != nil {
		a.GameURL, a.GameSHA1 = server.URL, server.SHA1
	}
	return a, nil
}

// chooseBuild returns the pinned build, or the newest STABLE one without a
// pin, nil for none.
func chooseBuild(builds []fillBuild, pin string) *fillBuild {
	slices.SortFunc(builds, func(x, y fillBuild) int { return cmp.Compare(y.ID, x.ID) }) // newest first
	i := slices.IndexFunc(builds, func(b fillBuild) bool {
		if pin != "" {
			return strconv.Itoa(b.ID) == pin
		}
		return strings.EqualFold(b.Channel, "STABLE")
	})
	if i < 0 {
		return nil
	}
	return &builds[i]
}
