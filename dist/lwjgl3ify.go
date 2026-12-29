package dist

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

// lwjgl3ify is a mod that runs Forge for Minecraft 1.7.10 on a current Java. It
// refuses a normal start and needs a launcher of its own, which its releases
// carry beside the mod.

// A modernForge is a combination that was tested as a whole. Add one only after
// starting, stopping and restoring a server with it on the runtime image.
type modernForge struct {
	game, forge, lwjgl3ify string
	javaMajor              int
	// sha256 is the launcher's, from the project's GitHub release.
	sha256 string
	// files are all the files that Forge's installer leaves for the launcher,
	// with their SHA-256.
	files map[string]string
	// opens are the packages the launcher needs opened, from the java9args.txt
	// of the same release.
	opens []string
}

var modernForges = []modernForge{
	{"1.7.10", "10.13.4.1614", "2.1.9", 21, "5a7d36095f7c4b9c2bc372e15f84c1f897cece3503553fa4937daadbed134c26", forge1614Files, lwjgl3ifyOpens},
	{"1.7.10", "10.13.4.1614", "2.1.16", 21, "1b54f31de3eec905602407a111958e54ca91e839891443cc3cc42a0c1ebc8323", forge1614Files, lwjgl3ifyOpens},
	{"1.7.10", "10.13.4.1614", "3.1.0", 21, "d23da7c37b2787b7b5581d40eac04df86550a053b1a850f42107115f59d75699", forge1614Files, lwjgl3ifyOpens},
}

// The installer's own downloads aren't all checked by it. These were compared
// with Maven Central, Mojang's libraries and the checksums in the installer.
var forge1614Files = map[string]string{
	"forge-1.7.10-10.13.4.1614-1.7.10-universal.jar":                                                                       "00d1ca02192c7efb87da95552ebf247021f1e1d642f86d0a03076314def11529",
	"minecraft_server.1.7.10.jar":                                                                                          "c70870f00c4024d829e154f7e5f4e885b02dd87991726a3308d81f513972f3fc",
	"libraries/com/google/guava/guava/17.0/guava-17.0.jar":                                                                 "8c36a80ea613d0b6b8040a17cf837c5bbe3677bc1b06a058a6c174fdb787ebbc",
	"libraries/com/typesafe/akka/akka-actor_2.11/2.3.3/akka-actor_2.11-2.3.3.jar":                                          "4ccbc821a417f0174c9734fc721f078177cacef94ded09c3775ebf40c6a7bdfd",
	"libraries/com/typesafe/config/1.2.1/config-1.2.1.jar":                                                                 "c160fbd78f51a0c2375a794e435ce2112524a6871f64d0331895e9e26ee8b9ee",
	"libraries/lzma/lzma/0.0.1/lzma-0.0.1.jar":                                                                             "0c3085cb93c3ef95d731c274b6f2dd195aa0405fe9328d69cab7f5e899d5e124",
	"libraries/net/minecraft/launchwrapper/1.12/launchwrapper-1.12.jar":                                                    "57f402b626d16cc2705bf2a37add7adbb074f0ca3b3102fa6e23aa303dae682f",
	"libraries/net/sf/jopt-simple/jopt-simple/4.5/jopt-simple-4.5.jar":                                                     "64335a48be6b142a7d0c13ec5c82a707857aa58c0234e6eda3eaca0e96eea51b",
	"libraries/org/apache/commons/commons-lang3/3.3.2/commons-lang3-3.3.2.jar":                                             "6b81d10754dadf184d386011486e6509c2cc0c3d33565ced4fb4402b9413d47d",
	"libraries/org/ow2/asm/asm-all/5.0.3/asm-all-5.0.3.jar":                                                                "09d44e6adddaab9fd89ea3164c439f71c755769fa8d3a940352ab3d2003b98ff",
	"libraries/org/scala-lang/plugins/scala-continuations-library_2.11/1.0.2/scala-continuations-library_2.11-1.0.2.jar":   "8dd0a4941f4564117cc991734ca36aa53dff6bb0be329f39eab46d8819f60d1a",
	"libraries/org/scala-lang/plugins/scala-continuations-plugin_2.11.1/1.0.2/scala-continuations-plugin_2.11.1-1.0.2.jar": "79329971a31ede7b6823f21a6ab765506b4093d9276debdc9dbe17b996884f2b",
	"libraries/org/scala-lang/scala-actors-migration_2.11/1.1.0/scala-actors-migration_2.11-1.1.0.jar":                     "b89d0beb76df20c7b2c2bee59ba53b802cc48566bc3e89ac96ce6361c5c2ee38",
	"libraries/org/scala-lang/scala-compiler/2.11.1/scala-compiler-2.11.1.jar":                                             "3aa616f5c56d2052fc5e3231f3e8cf1736f876caff0142a66096fc5b4dc87ae5",
	"libraries/org/scala-lang/scala-library/2.11.1/scala-library-2.11.1.jar":                                               "088bcb80f71b6e6a2a31d2fe7288c1fd64f19663ce281b924cdfab3fb105f4f3",
	"libraries/org/scala-lang/scala-parser-combinators_2.11/1.0.1/scala-parser-combinators_2.11-1.0.1.jar":                 "19495ce701fd9ba3c499c137e3ad5364acee8f87a01ef99e912f995a23fd4cb1",
	"libraries/org/scala-lang/scala-reflect/2.11.1/scala-reflect-2.11.1.jar":                                               "41938d1e89670979dd783102777a8b879999f4fb00a5b811b51c105b02a9d4f8",
	"libraries/org/scala-lang/scala-swing_2.11/1.0.1/scala-swing_2.11-1.0.1.jar":                                           "4a7c757d4d87dd37382bd777ad611b5875748aef148277cf25bb39eebb496d07",
	"libraries/org/scala-lang/scala-xml_2.11/1.0.2/scala-xml_2.11-1.0.2.jar":                                               "6c3338a4062c13dc2ce61630d9854d361a81656a4050e5080302f500dd4a8832",
}

// The three releases need the same. 2.1.9 misspells java.util.concurrent.atomic,
// which has no effect.
var lwjgl3ifyOpens = []string{
	"java.base/java.io", "java.base/java.lang.invoke", "java.base/java.lang.ref", "java.base/java.lang.reflect", "java.base/java.lang",
	"java.base/java.net.spi", "java.base/java.net", "java.base/java.nio.channels", "java.base/java.nio.charset", "java.base/java.nio.file", "java.base/java.nio",
	"java.base/java.text", "java.base/java.time.chrono", "java.base/java.time.format", "java.base/java.time.temporal", "java.base/java.time.zone", "java.base/java.time",
	"java.base/java.util.concurrent.atomic", "java.base/java.util.concurrent.locks", "java.base/java.util.jar", "java.base/java.util.zip", "java.base/java.util",
	"java.base/jdk.internal.loader", "java.base/jdk.internal.misc", "java.base/jdk.internal.ref", "java.base/jdk.internal.reflect", "java.base/sun.nio.ch",
	"java.desktop/com.sun.imageio.plugins.png", "java.desktop/sun.awt.image", "java.desktop/sun.awt",
	"java.sql.rowset/javax.sql.rowset.serial", "jdk.dynalink/jdk.dynalink.beans",
}

const (
	lwjgl3ifyJar     = "lwjgl3ify-forgePatches.jar"
	maxLwjgl3ifySize = 32 << 20
)

// UnsupportedLwjgl3ifyError is a combination that wasn't tested.
type UnsupportedLwjgl3ifyError struct {
	Game, Forge, Version string
	// Supported are the versions of lwjgl3ify for this game and Forge.
	Supported []string
}

func (e *UnsupportedLwjgl3ifyError) Error() string {
	if len(e.Supported) == 0 {
		return fmt.Sprintf("lwjgl3ify is not supported with Forge %s for Minecraft %s", e.Forge, e.Game)
	}
	return fmt.Sprintf("lwjgl3ify %s is not supported with Forge %s for Minecraft %s, only %s", e.Version, e.Forge, e.Game, strings.Join(e.Supported, ", "))
}

// CheckLoader refuses a loader version that asks for lwjgl3ify in a combination
// that wasn't tested, with an UnsupportedLwjgl3ifyError, or that is malformed.
func CheckLoader(sw runtimev1.Software) error {
	_, _, err := modernForgeOf(sw)
	return err
}

// modernForgeOf returns Forge's own version, and the tested combination that sw
// asks for, or nil for a normal start.
func modernForgeOf(sw runtimev1.Software) (forge string, m *modernForge, err error) {
	forge, version, err := sw.Lwjgl3ify()
	if err != nil || version == "" {
		return forge, nil, err
	}
	var supported []string
	for i := range modernForges {
		if m := &modernForges[i]; m.game == sw.Version && m.forge == forge {
			if m.lwjgl3ify == version {
				return forge, m, nil
			}
			supported = append(supported, m.lwjgl3ify)
		}
	}
	return forge, nil, &UnsupportedLwjgl3ifyError{Game: sw.Version, Forge: forge, Version: version, Supported: supported}
}

func (a *Artifact) modernForge() (forge string, m *modernForge, err error) {
	return modernForgeOf(runtimev1.Software{Type: a.Software.Type(), Version: a.Version, LoaderVersion: a.LoaderVersion})
}

func (m *modernForge) url() string {
	return "https://github.com/GTNewHorizons/lwjgl3ify/releases/download/" + m.lwjgl3ify + "/lwjgl3ify-" + m.lwjgl3ify + "-forgePatches.jar"
}

// prepare checks everything the launcher runs against the reviewed list, and
// writes our own launch arguments. A pack's never count.
func (m *modernForge) prepare(loader, argFile string) error {
	missing := maps.Clone(m.files)
	missing[lwjgl3ifyJar] = m.sha256
	err := filepath.WalkDir(loader, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, err := filepath.Rel(loader, path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		sum, ok := missing[name]
		if !ok || !entry.Type().IsRegular() {
			return fmt.Errorf("Forge's installer left an unexpected file: %s", name)
		}
		delete(missing, name)
		return verifyFile(path, sum)
	})
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("Forge's installer left files out: %s", strings.Join(slices.Sorted(maps.Keys(missing)), ", "))
	}
	lines := []string{
		"-Djava.system.class.loader=com.gtnewhorizons.retrofuturabootstrap.RfbSystemClassLoader",
		// Joining with hundreds of mods can take longer than the usual 30 seconds.
		"-Dfml.readTimeout=180",
	}
	for _, p := range m.opens {
		lines = append(lines, "--add-opens", p+"=ALL-UNNAMED")
	}
	lines = append(lines, "--add-opens", "jdk.naming.dns/com.sun.jndi.dns=ALL-UNNAMED,java.naming", "-jar", filepath.Join(loader, lwjgl3ifyJar))
	if !argToken(lines[len(lines)-1]) {
		return errors.New("the installation's path cannot appear in a Java argfile")
	}
	return os.WriteFile(argFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}
