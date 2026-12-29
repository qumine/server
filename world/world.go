// Package world inspects the world in a data directory. Whoever runs the
// server controls everything it reads, so results are hints.
package world

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/props"
	"github.com/qumine/server/zipguard"
)

// Inspect reports the main world's data version and the detected software.
// It reads world/, the only world the server runs, so it belongs after
// NormalizeLevelName.
func Inspect(dataDir string) (agentv1.WorldInfo, error) {
	var info agentv1.WorldInfo
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return info, err
	}
	defer root.Close()
	if native := nativeFormat(root); native != "" {
		info.SoftwareType = string(native)
		return info, nil
	}
	f, _, err := datadir.OpenRegular(root, path.Join(datadir.LevelName, "level.dat"))
	if errors.Is(err, fs.ErrNotExist) {
		f, _, err = datadir.OpenRegular(root, path.Join(datadir.LevelName, "level.dat_old"))
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return info, err
	default:
		dv, err := dataVersion(f)
		f.Close()
		if err != nil && !errors.Is(err, errNoTag) {
			return info, fmt.Errorf("reading %s/level.dat: %w", datadir.LevelName, err)
		}
		info.DataVersion = dv
		info.SoftwareType = string(runtimev1.SoftwareVanilla)
	}
	if t := detectSoftware(root); t != "" {
		info.SoftwareType = string(t)
	}
	return info, nil
}

// levelName returns level-name from server.properties, cleaned, since the
// server opens ./survival/ as survival, and whether it is set. Names that
// are not a folder inside the data directory count as "world".
func levelName(properties *props.Properties) (string, bool) {
	v, ok := properties.Get("level-name")
	if !ok {
		return datadir.LevelName, false
	}
	v = path.Clean(strings.TrimSpace(v))
	if v == "." || !fs.ValidPath(v) || strings.Contains(v, `\`) {
		return datadir.LevelName, true
	}
	return v, true
}

// notWorld reports whether a top-level folder can never be a world: the
// agent's state and the file system's lost+found.
func notWorld(name string) bool {
	top, _, _ := strings.Cut(name, "/")
	return top == datadir.StateDir || top == "lost+found"
}

// javaWorlds are the top-level folders that hold a world by the level file,
// leaving out Bukkit's dimension folders, which have one too.
func javaWorlds(root *os.Root, level string) ([]string, error) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	var worlds []string
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() && !notWorld(n) && !strings.HasSuffix(n, "_nether") && !strings.HasSuffix(n, "_the_end") && exists(root, path.Join(n, level)) {
			worlds = append(worlds, n)
		}
	}
	return worlds, nil
}

// soleWorld returns the only world among the top-level folders, or "world"
// when there is none. Those with level.dat come first: level.dat_old counts only
// without any.
func soleWorld(root *os.Root) (string, error) {
	var worlds []string
	for _, level := range levelFiles {
		var err error
		if worlds, err = javaWorlds(root, level); err != nil {
			return "", err
		}
		if len(worlds) > 0 {
			break
		}
	}
	switch len(worlds) {
	case 0:
		return datadir.LevelName, nil
	case 1:
		return worlds[0], nil
	}
	return "", fmt.Errorf("there are several worlds (%s) and no level-name in server.properties to tell which one the server ran; the runtime only runs %q, so keep one of them or set level-name", strings.Join(worlds, ", "), datadir.LevelName)
}

// unclearWorld refuses data whose worlds are not where level says, or not
// complete there. The server would start a new one beside them, or run one that
// isn't its owner's.
func unclearWorld(root *os.Root, level string) error {
	if hasLevel(root, ".") {
		return fmt.Errorf("the world's files are at the top, beside server.properties: move them into a folder named %q", datadir.LevelName)
	}
	for _, file := range levelFiles {
		worlds, err := javaWorlds(root, file)
		if err != nil {
			return err
		}
		if len(worlds) > 0 {
			return fmt.Errorf("the server's world is %q, which has no level.dat, and there are others (%s). Set level-name in server.properties to the folder of the right one. If that has only level.dat_old, rename it to level.dat", level, strings.Join(worlds, ", "))
		}
	}
	return nil
}

func exists(root *os.Root, name string) bool {
	_, err := root.Lstat(name)
	return err == nil
}

func fileContains(root *os.Root, name, substr string) bool {
	f, _, err := datadir.OpenRegular(root, name)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	n, _ := f.Read(buf)
	return strings.Contains(string(buf[:n]), substr)
}

// detectSoftware looks for files each distribution creates. Mod loaders
// win, because a modded world needs its loader: their own files, then the
// agent's marker, then the jars in mods/. Paper stands for every server
// with Bukkit's world layout.
func detectSoftware(root *os.Root) runtimev1.SoftwareType {
	marker := markerType(root)
	if t := loaderFiles(root); t != "" {
		// NeoForge for 1.20.1 writes Forge's files.
		if t == runtimev1.SoftwareForge && marker == runtimev1.SoftwareNeoForge {
			return marker
		}
		return t
	}
	if marker.ModLoader() {
		return marker
	}
	if t := modsLoader(root); t != "" && t != runtimev1.SoftwareForge {
		return t
	}
	switch {
	case exists(root, "config/paper-global.yml"), exists(root, "config/paper-world-defaults.yml"),
		exists(root, "paper.yml"), exists(root, "purpur.yml"), exists(root, "spigot.yml"):
		return runtimev1.SoftwarePaper
	case exists(root, "bukkit.yml"):
		// A Vanilla owner can stage this file for a future upgrade. The
		// pre-update backup then contains it even though Bukkit has never
		// opened the world. Never discount actual split dimension folders.
		if marker != runtimev1.SoftwareVanilla || exists(root, "world_nether") || exists(root, "world_the_end") {
			return runtimev1.SoftwarePaper
		}
	}
	return ""
}

// forgeOrNeoForge reports whether only the jars in mods/ show that a world
// detected as Vanilla needs Forge or NeoForge. They cannot tell which:
// NeoForge for 1.20.1 to 1.20.4 used Forge's mods.toml. Naming Forge in
// Inspect would make the operator refuse NeoForge. The agent's marker wins,
// so a stray mod does not lock out the server that ran here last.
func forgeOrNeoForge(root *os.Root) bool {
	return markerType(root) == "" && modsLoader(root) == runtimev1.SoftwareForge
}

// loaderFiles looks for the files a mod loader creates or installs.
func loaderFiles(root *os.Root) runtimev1.SoftwareType {
	forgeJars, _ := fs.Glob(root.FS(), "forge-*.jar")
	switch {
	case exists(root, "config/neoforge-server.toml"), exists(root, "config/neoforge-common.toml"),
		exists(root, path.Join(datadir.LevelName, "serverconfig/neoforge-server.toml")),
		exists(root, "libraries/net/neoforged"),
		fileContains(root, "run.sh", "net/neoforged"), fileContains(root, "unix_args.txt", "neoforged"):
		return runtimev1.SoftwareNeoForge
	case exists(root, "config/forge-server.toml"), exists(root, "config/forge-common.toml"),
		exists(root, path.Join(datadir.LevelName, "serverconfig/forge-server.toml")),
		exists(root, "libraries/net/minecraftforge"),
		fileContains(root, "run.sh", "net/minecraftforge"), len(forgeJars) > 0:
		return runtimev1.SoftwareForge
	case exists(root, ".cache/quilt_loader"), exists(root, ".quilt"), exists(root, "quilt-server-launcher.properties"), exists(root, "quilt-server-launch.jar"):
		return runtimev1.SoftwareQuilt
	case exists(root, ".fabric"), exists(root, "fabric-server-launcher.properties"), exists(root, "fabric-server-launch.jar"):
		return runtimev1.SoftwareFabric
	}
	return ""
}

// markerType returns the last software that prepared this volume.
func markerType(root *os.Root) runtimev1.SoftwareType {
	data, err := datadir.ReadRegular(root, datadir.SoftwareMarker, 64<<10)
	var m struct {
		Type runtimev1.SoftwareType `json:"type"`
	}
	if err != nil || json.Unmarshal(data, &m) != nil {
		return ""
	}
	return m.Type
}

// maxModJars is how many jars in mods/ modsLoader reads.
const maxModJars = 32

// modsLoader returns the loader the jars in mods/ were built for, if they
// agree. Jars for several loaders say nothing.
func modsLoader(root *os.Root) runtimev1.SoftwareType {
	entries, err := fs.ReadDir(root.FS(), "mods")
	if err != nil {
		return ""
	}
	found := map[runtimev1.SoftwareType]bool{}
	read := 0
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".jar") {
			continue
		}
		if read == maxModJars {
			break
		}
		read++
		if t := jarLoader(root, path.Join("mods", e.Name())); t != "" {
			found[t] = true
		}
	}
	if found[runtimev1.SoftwareNeoForge] {
		delete(found, runtimev1.SoftwareForge) // an old NeoForge mod
	}
	return only(found)
}

func only(found map[runtimev1.SoftwareType]bool) runtimev1.SoftwareType {
	if len(found) == 1 {
		for t := range found {
			return t
		}
	}
	return ""
}

// jarLoader returns the only loader a mod jar names, from its zip central
// directory alone. Forge may mean NeoForge, see forgeOrNeoForge.
func jarLoader(root *os.Root, name string) runtimev1.SoftwareType {
	f, size, err := datadir.OpenRegular(root, name)
	if err != nil {
		return ""
	}
	defer f.Close()
	if err := zipguard.CheckJar(f, size); err != nil {
		return ""
	}
	zr, err := zip.NewReader(f, size)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return ""
	}
	found := map[runtimev1.SoftwareType]bool{}
	for _, zf := range zr.File {
		switch zf.Name {
		case "quilt.mod.json":
			found[runtimev1.SoftwareQuilt] = true
		case "fabric.mod.json":
			found[runtimev1.SoftwareFabric] = true
		case "META-INF/neoforge.mods.toml":
			found[runtimev1.SoftwareNeoForge] = true
		case "META-INF/mods.toml":
			found[runtimev1.SoftwareForge] = true
		}
	}
	return only(found)
}

// NormalizeLevelName moves a world with a custom level-name, and Bukkit's
// dimension folders, to "world", and returns the old name. Without a
// level-name or a "world" folder, the only world there is counts as the
// active one. It fails, and moves nothing, when the world is in a
// subfolder, a destination exists or the world is ambiguous: the server
// would start another world than the active one. A Bedrock world moves to
// "worlds/world" in the same way.
func NormalizeLevelName(dataDir string) (string, error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if old, found, err := normalizeBedrock(root); found || err != nil {
		return old, err
	}
	data, err := datadir.ReadRegular(root, "server.properties", datadir.MaxConfigBytes)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	haveProperties := err == nil
	p := props.Parse(data)
	level, set := levelName(p)
	if !set && !exists(root, datadir.LevelName) {
		if level, err = soleWorld(root); err != nil {
			return "", err
		}
	}
	if level == datadir.LevelName || !exists(root, path.Join(level, "level.dat")) {
		// A world with level.dat always comes first, also a Bedrock one.
		if exists(root, path.Join(datadir.LevelName, "level.dat")) || isBedrockWorld(root, path.Join(bedrockWorlds, datadir.LevelName)) {
			return "", nil
		}
		complete, err := javaWorlds(root, "level.dat")
		if err != nil {
			return "", err
		}
		save, trace, err := findSave(root, level)
		switch {
		case err != nil:
			return "", err
		case level == datadir.LevelName && save != SaveNone:
			return "", nil // It is where the server looks (FindSave).
		case save == SaveNone || save == SaveReadable && len(complete) > 0:
			return "", unclearWorld(root, level)
		case save == SaveDamaged:
			return "", DamagedError(level, trace)
		}
	}
	if notWorld(level) {
		return "", fmt.Errorf("level-name %q names the agent's state or lost+found, which hold no world; set level-name to the world's folder", level)
	}
	if strings.Contains(level, "/") {
		return "", fmt.Errorf("the active world %q is in a subfolder; the runtime only runs %q, so move the world to the top level and set level-name to its folder", level, datadir.LevelName)
	}
	var moves [][2]string
	for _, suffix := range []string{"", "_nether", "_the_end"} {
		from, to := level+suffix, datadir.LevelName+suffix
		if !exists(root, from) {
			continue
		}
		if exists(root, to) {
			return "", fmt.Errorf("the active world's folder %q cannot be moved to %q, which exists too; the runtime only runs %q, so remove or rename one of them", from, to, datadir.LevelName)
		}
		moves = append(moves, [2]string{from, to})
	}
	var rendered []byte
	if haveProperties {
		p.Set("level-name", datadir.LevelName)
		rendered = p.Bytes("Minecraft server properties")
		if len(rendered) > datadir.MaxConfigBytes {
			return "", fmt.Errorf("rendered server.properties: %w", datadir.ErrReadLimit)
		}
	}
	for _, m := range moves {
		if err := root.Rename(m[0], m[1]); err != nil {
			return "", fmt.Errorf("renaming world %s to %s: %w", m[0], m[1], err)
		}
	}
	if haveProperties {
		if err := datadir.WriteFileAtomic(filepath.Join(dataDir, "server.properties"), rendered, 0644); err != nil {
			return level, err
		}
	}
	return level, nil
}

// Native servers have distinct storage formats. Never infer compatibility
// between them and a Java world just because the game version matches.
func nativeFormat(root *os.Root) runtimev1.SoftwareType {
	if exists(root, "worlds/world/level.dat") {
		return runtimev1.SoftwareBedrock
	}
	last := markerType(root)
	if last.Native() {
		return last
	}
	if last == "" && exists(root, "pumpkin.toml") && hasLevel(root, datadir.LevelName) && exists(root, "data/ops.json") {
		return runtimev1.SoftwarePumpkin
	}
	return ""
}

func CheckFormat(root *os.Root, target runtimev1.SoftwareType) error {
	old := nativeFormat(root)
	if exists(root, "world/level.dat") && exists(root, "worlds/world/level.dat") {
		return errors.New("volume contains both Java and Bedrock world paths: use a separate volume per world")
	}
	if old != "" && old != target || old == "" && target.Native() && hasLevel(root, datadir.LevelName) {
		return fmt.Errorf("existing world cannot be opened by %s: use a separate volume for each world format", target)
	}
	return nil
}

// CheckUpgrade guards a standalone install as well as an operator-managed
// one. A software marker by itself (e.g. after a failed first boot) is
// insufficient evidence for a Java world downgrade. It returns the saved Java
// data version, or zero if unknown.
func CheckUpgrade(dir string, target runtimev1.SoftwareType, dataVersion int32) (int32, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	if err := CheckFormat(root, target); err != nil {
		return 0, err
	}
	if target.Native() || !hasLevel(root, datadir.LevelName) {
		return 0, nil
	}
	info, err := Inspect(dir)
	if err != nil {
		return 0, err
	}
	from := runtimev1.SoftwareType(info.SoftwareType)
	if from == runtimev1.SoftwareVanilla && target != runtimev1.SoftwareForge && target != runtimev1.SoftwareNeoForge && forgeOrNeoForge(root) {
		return 0, fmt.Errorf("world with Forge or NeoForge mods cannot be opened by %s. Select the loader it used, or remove the mods if it never used one", target)
	}
	if !target.CanOpen(from) {
		return 0, fmt.Errorf("world saved by %s cannot be opened by %s. Use a new volume or restore a compatible backup", info.SoftwareType, target)
	}
	if dataVersion > 0 && info.DataVersion > dataVersion {
		return 0, fmt.Errorf("world data version %d is newer than the selected %s runtime (%d). Restore a matching backup before downgrading", info.DataVersion, target, dataVersion)
	}
	return info.DataVersion, nil
}
