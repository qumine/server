package agent

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/modpack"
)

// Mod loaders say early in a long log which mod keeps the server from
// starting, and the last lines often don't repeat it. causes says it in one
// line each, which come first in the termination message: Operator keeps only
// the first 1024 bytes of it. Platforms read them (docs/runtime.md).
//
// Mods write the log, so it only says where to look. What causes repeats are
// IDs that it found in the installed mods itself: no names, paths or messages.

const (
	maxCauses = 4
	// outputFollows ends the agent's own lines: what comes after it is output.
	outputFollows = "last output:"
)

var (
	ansi  = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	modID = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,63}$`)
	// Fabric and Quilt, then Forge and NeoForge.
	missingMod   = regexp.MustCompile(` requires .+ of ([a-z][a-z0-9_-]{1,63}), which is missing!`)
	requestedMod = regexp.MustCompile(`Mod ID: '([a-z][a-z0-9_]{1,63})', Requested by: .*Actual version: '\[MISSING\]'`)
	failedMod    = regexp.MustCompile(`(?:Failed to create mod instance\. ModID: |due to errors, provided by ')([a-z][a-z0-9_-]{1,63})\b`)
	// What only a player's game has, in the error of a mod.
	clientError = regexp.MustCompile(`for invalid dist DEDICATED_SERVER|in environment type SERVER|java\.awt\.HeadlessException|NoClassDefFoundError: net/minecraft/client/`)
	noLWJGL     = regexp.MustCompile(`Module org\.lwjgl not found`)
	// The lines of an error after its first.
	errorLine = regexp.MustCompile(`^(\s+(at |\.\.\. |\S+Exception|\S+Error)|Caused by: |[\w.$]+(Exception|Error)\b)`)
)

// causes says which mods kept the server from starting, from its output and
// the mods installed, or nothing.
func causes(output []string, installed func() modpack.InstalledMods) []string {
	lines := make([]string, len(output))
	for i, l := range output {
		lines[i] = strings.TrimSuffix(ansi.ReplaceAllString(l, ""), "\r")
	}
	var missing, failed []string
	client := map[string]bool{} // by mod: whether its error shows it's for clients
	lwjgl := false
	for i, l := range lines {
		lwjgl = lwjgl || noLWJGL.MatchString(l)
		if m := missingMod.FindStringSubmatch(l); m != nil {
			missing = append(missing, m[1])
		} else if m := requestedMod.FindStringSubmatch(l); m != nil {
			missing = append(missing, m[1])
		} else if m := failedMod.FindStringSubmatch(l); m != nil {
			failed = append(failed, m[1])
			for _, next := range lines[i+1:] {
				if !errorLine.MatchString(next) {
					break
				}
				client[m[1]] = client[m[1]] || clientError.MatchString(next)
			}
		}
	}
	if len(missing)+len(failed) == 0 && !lwjgl {
		return nil
	}

	mods := installed()
	var out []string
	add := func(what string, ids ...any) {
		line := "cause: " + fmt.Sprintf(what, ids...)
		if len(out) < maxCauses && !slices.Contains(out, line) && !slices.ContainsFunc(ids, func(id any) bool { return !modID.MatchString(id.(string)) }) {
			out = append(out, line)
		}
	}
	for _, id := range missing {
		if by := mods.Missing[id]; by != "" {
			add("%s requires %s, which is missing", by, id)
		}
	}
	if len(out) > 0 {
		return out // without a mod it requires, no other error means much
	}
	for _, id := range failed {
		if !mods.IDs[id] {
			continue
		}
		if client[id] {
			add("%s only works on clients", id)
		} else {
			add("%s failed to load", id)
		}
	}
	// The error names the library alone, which one mod for clients brings.
	if lwjgl && len(mods.LWJGL) == 1 {
		add("%s only works on clients", mods.LWJGL[0])
	}
	return out
}

// startFailure is what the termination message says of a server that exited
// before it was ready: how, what kept it from starting and its last lines.
func (s *supervisor) startFailure(how string) error {
	found := causes(s.logs.Tail(10000), func() modpack.InstalledMods {
		d, err := datadir.Open(s.opts.Paths.Data)
		if err != nil {
			return modpack.InstalledMods{}
		}
		defer d.Close()
		return modpack.ReadInstalledMods(context.Background(), d, s.software)
	})
	for _, c := range found {
		s.opts.Log.Error("the server could not start", "cause", strings.TrimPrefix(c, "cause: "))
	}
	return fmt.Errorf("%s\n%s\n%s", how, strings.Join(append(found, outputFollows), "\n"), lastLines(s.logs, 20, 3000))
}
