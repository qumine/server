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
	if name == "" || top == "lost+found" || name == datadir.Tmp || strings.HasPrefix(name, datadir.Tmp+"/") ||
		name == datadir.Restoring || strings.HasPrefix(name, datadir.Restoring+"/") {
		return "", false
	}
	return name, true
}

// decideLayout maps a world folder to "world": an archive root with
// level.dat but no server.properties, or a single top-level directory with
// level.dat. It strips a single top-level directory that holds
// server.properties or <x>/level.dat, unless that is Bedrock's worlds/world,
// which has its chunks in db/.
func decideLayout(entries []entryInfo) mapping {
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
			levelDat = levelDat || e.name == "level.dat" && e.kind == kindFile
			serverProperties = serverProperties || e.name == "server.properties"
		}
	}
	if levelDat && !serverProperties {
		return mapping{to: datadir.LevelName}
	}
	if len(tops) != 1 || fileAtTop {
		return mapping{}
	}
	var d string
	for t := range tops {
		d = t
	}
	has := func(rel string) bool {
		for _, e := range entries {
			if e.name == d+"/"+rel && e.kind == kindFile {
				return true
			}
		}
		return false
	}
	hasNestedWorld := func() bool {
		for _, e := range entries {
			parts := strings.Split(e.name, "/")
			if len(parts) == 3 && parts[0] == d && parts[2] == "level.dat" && e.kind == kindFile {
				return true
			}
		}
		return false
	}
	bedrock := d == "worlds" && slices.ContainsFunc(entries, func(e entryInfo) bool {
		return strings.HasPrefix(e.name, "worlds/world/db/")
	})
	switch {
	case has("server.properties"):
		return mapping{from: d}
	case has("level.dat"):
		if d == datadir.LevelName {
			return mapping{}
		}
		return mapping{from: d, to: datadir.LevelName}
	case hasNestedWorld() && !bedrock:
		return mapping{from: d}
	}
	return mapping{}
}
