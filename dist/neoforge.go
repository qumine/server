package dist

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

const neoForgeGroup = "releases/net/neoforged"

// neoForgeModule returns the artifact NeoForge publishes a game's versions
// as, and what its Maven puts before each. NeoForge began for 1.20.1 as a
// fork of Forge 47.1, under Forge's artifact name and version scheme.
func neoForgeModule(game string) (artifact, before string) {
	if game == "1.20.1" {
		return "forge", game + "-"
	}
	return "neoforge", ""
}

type neoForgeVersions struct {
	Versions []string `json:"versions"`
}

// neoForgePrefix maps a game version to the prefix of its NeoForge
// versions: 1.A[.B] to "A.B." (B=0 when missing), and year versions
// Y.M[.P] to "Y.M.P." (P=0 when missing), so 26.1 is "26.1.0.", which
// 26.1.1's and 26.1.2's versions do not match. 1.20.1 has Forge's "47.1.".
func neoForgePrefix(game string) (string, error) {
	if game == "1.20.1" {
		return "47.1.", nil
	}
	parts := strings.Split(game, ".")
	for _, p := range parts {
		if _, err := strconv.ParseUint(p, 10, 16); err != nil {
			return "", fmt.Errorf("no NeoForge version scheme for Minecraft %q", game)
		}
	}
	switch {
	case parts[0] == "1" && (len(parts) == 2 || len(parts) == 3):
		parts = append(parts[1:], "0")[:2]
	case parts[0] != "1" && parts[0] != "0" && (len(parts) == 2 || len(parts) == 3):
		parts = append(parts, "0")[:3]
	default:
		return "", fmt.Errorf("no NeoForge version scheme for Minecraft %q", game)
	}
	return strings.Join(parts, ".") + ".", nil
}

// preRelease reports whether a loader version is a pre-release: anything
// with a "-" suffix, such as -beta or -alpha.1+snapshot-2.
func preRelease(v string) bool { return strings.Contains(v, "-") }

// resolveNeoForge picks the NeoForge version (the newest one that is not
// a pre-release unless pinned) and its installer.
func (c *Client) resolveNeoForge(ctx context.Context, a *Artifact, pin string) error {
	maven := cmp.Or(c.NeoForgeURL, defaultNeoForgeURL)
	prefix, err := neoForgePrefix(a.Version)
	if err != nil {
		return err
	}
	v := pin
	if v == "" {
		if v, err = c.newestNeoForge(ctx, maven, a.Version, prefix); err != nil {
			return err
		}
	} else if !strings.HasPrefix(v, prefix) {
		return fmt.Errorf("NeoForge %s is not for Minecraft %s (its versions start with %s)", v, a.Version, prefix)
	}
	if !runtimev1.ValidPin(v) {
		return fmt.Errorf("invalid NeoForge version %q", v)
	}
	name, before := neoForgeModule(a.Version)
	installer := fmt.Sprintf("%s/%s/%s/%s/%s-%s-installer.jar", maven, neoForgeGroup, name, before+v, name, before+v)
	alg, digest, err := c.sidecar(ctx, installer)
	if err != nil {
		return fmt.Errorf("NeoForge %s installer: %w", v, err)
	}
	a.LoaderVersion = v
	a.URL, a.Algorithm, a.Digest = installer, alg, digest
	return nil
}

// newestNeoForge returns the newest version with the prefix that is not a
// pre-release.
func (c *Client) newestNeoForge(ctx context.Context, maven, game, prefix string) (string, error) {
	name, before := neoForgeModule(game)
	var list neoForgeVersions
	if _, err := c.getJSON(ctx, fmt.Sprintf("%s/api/maven/versions/%s/%s", maven, neoForgeGroup, name), &list); err != nil {
		return "", err
	}
	var newest, newestPre string
	for _, v := range list.Versions {
		v, ok := strings.CutPrefix(v, before)
		if !ok || !strings.HasPrefix(v, prefix) {
			continue
		}
		best := &newest
		if preRelease(v) {
			best = &newestPre
		}
		if *best == "" || CompareVersions(v, *best) > 0 {
			*best = v
		}
	}
	switch {
	case newest != "":
		return newest, nil
	case newestPre != "":
		return "", fmt.Errorf("NeoForge for Minecraft %s has only pre-releases (newest %s); pin one explicitly", game, newestPre)
	}
	return "", fmt.Errorf("NeoForge has no version for Minecraft %s", game)
}

// CompareVersions compares dotted numeric versions part by part, ignoring
// any "-" or "+" suffix; a missing part counts as 0. Versions equal by
// number compare by their suffixes as strings, and a release ranks above
// any pre-release of the same number.
func CompareVersions(x, y string) int {
	xn, xs := splitVersion(x)
	yn, ys := splitVersion(y)
	for i := range max(len(xn), len(yn)) {
		var a, b uint64
		if i < len(xn) {
			a = xn[i]
		}
		if i < len(yn) {
			b = yn[i]
		}
		if c := cmp.Compare(a, b); c != 0 {
			return c
		}
	}
	switch {
	case xs == ys:
		return 0
	case xs == "":
		return 1
	case ys == "":
		return -1
	}
	return strings.Compare(xs, ys)
}

func splitVersion(v string) ([]uint64, string) {
	num, suffix := v, ""
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		num, suffix = v[:i], v[i:]
	}
	var out []uint64
	for p := range strings.SplitSeq(num, ".") {
		n, _ := strconv.ParseUint(p, 10, 64)
		out = append(out, n)
	}
	return out, suffix
}

// librariesRE finds a relative "libraries" that starts a path in
// unix_args.txt: at the start of a line or after whitespace, ':' or '='.
// RE2 has no lookahead, so rewriteArgs checks what follows.
var librariesRE = regexp.MustCompile(`(?m)(?:^|[\s:=])libraries`)

// rewriteArgs makes every relative libraries path in a Forge or NeoForge
// unix_args.txt absolute under libDir. Both NeoForge formats (1.21.1's
// module path and 26.x's class path) only refer to libraries that way. It
// returns the number of paths rewritten.
func rewriteArgs(args, libDir string) (string, int) {
	var b strings.Builder
	n, last := 0, 0
	for _, m := range librariesRE.FindAllStringIndex(args, -1) {
		end := m[1]
		if end < len(args) && !strings.ContainsRune("/ \t\r\n\v\f", rune(args[end])) {
			continue // e.g. -Dfml.librariesX
		}
		start := end - len("libraries")
		b.WriteString(args[last:start])
		b.WriteString(libDir)
		last = end
		n++
	}
	b.WriteString(args[last:])
	return b.String(), n
}
