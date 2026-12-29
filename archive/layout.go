package archive

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/qumine/server/datadir"
)

type entryInfo struct {
	name, linkname string
	kind           kind
}

// mapping maps the archive's top level onto the data directory, skipping
// __MACOSX (macOS resource forks) and lost+found.
type mapping struct {
	from, to string // prefix rewrite; from == "" is the archive root
}

func (m mapping) String() string {
	switch {
	case m.from == "" && m.to != "":
		return fmt.Sprintf("mapped the archive root, a world folder, to %q", m.to)
	case m.from == "":
		return "archive root is the data directory"
	case m.to == "":
		return fmt.Sprintf("stripped top-level directory %q", m.from)
	default:
		return fmt.Sprintf("mapped world folder %q to %q", m.from, m.to)
	}
}

func (m mapping) apply(name string) (string, bool) {
	top, _, _ := strings.Cut(name, "/")
	if top == "__MACOSX" {
		return "", false
	}
	switch {
	case m.from == "":
		if m.to != "" {
			name = m.to + "/" + name
		}
	case name == m.from:
		if m.to == "" {
			return "", false
		}
		name = m.to
	case strings.HasPrefix(name, m.from+"/"):
		name = path.Join(m.to, strings.TrimPrefix(name, m.from+"/"))
	}
	top, _, _ = strings.Cut(name, "/")
	if name == "" || top == "lost+found" || name == datadir.Host || name == datadir.Tmp || strings.HasPrefix(name, datadir.Tmp+"/") ||
		name == datadir.Restoring || strings.HasPrefix(name, datadir.Restoring+"/") {
		return "", false
	}
	return name, true
}

// bedrockWorld is where Bedrock keeps the world the runtime runs.
const bedrockWorld = "worlds/" + datadir.LevelName

// decideLayout finds the world, or the server folder around it. A world with
// level.dat always counts first, wherever it is. Only without any does
// level.dat_old, which is all that a crash can leave of a Java world, and what
// then isn't clear is refused.
func decideLayout(entries []entryInfo) (mapping, error) {
	m := layoutOf(entries, "level.dat")
	var old []string
	world := false
	for _, e := range entries {
		name, ok := m.apply(e.name)
		if !ok || e.kind != kindFile {
			continue
		}
		folder, file := path.Split(name)
		folder = path.Clean(folder)
		switch depth := strings.Count(name, "/"); {
		case file == "level.dat" && depth == 1 && !dimensionFolder(folder), file == "CURRENT" && path.Base(folder) == "db":
			return m, nil
		case name == datadir.LevelName+"/level.dat_old":
			world = true // where the server looks, whatever else there is
		case file == "level.dat_old" && depth <= 2 && !dimensionFolder(folder):
			old = append(old, e.name)
		}
	}
	if world || len(old) == 0 {
		return m, nil
	}
	m = layoutOf(entries, "level.dat_old")
	if m.to != "" && len(old) > 1 {
		return m, fmt.Errorf("the archive has several worlds without level.dat (%s), so it isn't clear which one the server ran. Keep only that one", strings.Join(old, ", "))
	}
	return m, nil
}

// dimensionFolder reports whether it is one of Bukkit's, which have a level.dat
// of their own beside the world's.
func dimensionFolder(name string) bool {
	return strings.HasSuffix(name, "_nether") || strings.HasSuffix(name, "_the_end")
}

// layoutOf maps a world folder to "world", or a Bedrock one to
// "worlds/world": an archive root with the level file but no
// server.properties, as in a .mcworld, or a single top-level directory with the
// level file. It strips a single top-level directory that holds
// server.properties, <x>/<level> or a Bedrock server's worlds folder, unless it
// is that folder itself. Bedrock worlds have their chunks in db/.
func layoutOf(entries []entryInfo, level string) mapping {
	tops := map[string]bool{}
	fileAtTop, levelDat, serverProperties := false, false, false
	for _, e := range entries {
		top, _, nested := strings.Cut(e.name, "/")
		if top == "__MACOSX" {
			continue
		}
		tops[top] = true
		if !nested && e.kind != kindDir {
			fileAtTop = true
			levelDat = levelDat || e.name == level && e.kind == kindFile
			serverProperties = serverProperties || e.name == "server.properties"
		}
	}
	has := func(pattern ...string) bool {
		return slices.ContainsFunc(entries, func(e entryInfo) bool { return e.kind == kindFile && matches(e.name, pattern) })
	}
	if levelDat && !serverProperties {
		if has("db", "CURRENT") {
			return mapping{to: bedrockWorld}
		}
		return mapping{to: datadir.LevelName}
	}
	if len(tops) != 1 || fileAtTop {
		return mapping{}
	}
	var d string
	for t := range tops {
		d = t
	}
	switch {
	case has(d, "server.properties"):
		return mapping{from: d}
	case has(d, level):
		if has(d, "db", "CURRENT") {
			return mapping{from: d, to: bedrockWorld}
		}
		if d == datadir.LevelName {
			return mapping{}
		}
		return mapping{from: d, to: datadir.LevelName}
	case d == "worlds" && has(d, "*", "db", "CURRENT"):
		return mapping{}
	case has(d, "*", level), has(d, "worlds", "*", "db", "CURRENT"):
		return mapping{from: d}
	}
	return mapping{}
}

// matches reports whether name has exactly these parts, where "*" is any.
func matches(name string, parts []string) bool {
	for i, want := range parts {
		part, rest, more := strings.Cut(name, "/")
		if want != "*" && part != want || more != (i < len(parts)-1) {
			return false
		}
		name = rest
	}
	return true
}
