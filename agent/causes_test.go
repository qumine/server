package agent

import (
	"slices"
	"strings"
	"testing"

	"github.com/qumine/server/modpack"
)

// The logs are of popular modpacks, shortened.
func TestCauses(t *testing.T) {
	mods := modpack.InstalledMods{
		IDs:     map[string]bool{"fastquit": true, "lilac": true, "optigui": true, "reforgedplaymod": true, "minecraft": false},
		Missing: map[string]string{"athena": "chipped", "s_lib": "effect_limiter", "equator": "cabricality", "architectury": "dragonlib", "odd": "Joe 203.0.113.7"},
		LWJGL:   []string{"reforgedplaymod"},
	}
	for _, c := range []struct {
		name, log string
		want      []string
	}{
		{"Forge and NeoForge", "\x1b[m\x1b[32m[00:32:21] [modloading-worker-0/ERROR] [FMLModContainer/LOADING]: Failed to create mod instance. ModID: fastquit, class com.kingcontaria.fastquit.FastQuit\n" +
			"java.lang.reflect.InvocationTargetException: null\n\tat java.lang.reflect.Constructor.newInstance(Unknown Source)\n" +
			"Caused by: java.lang.RuntimeException: Attempted to load class net/minecraft/client/Minecraft for invalid dist DEDICATED_SERVER\n\t... 7 more\n" +
			"[00:32:22] [modloading-worker-0/ERROR] [FMLModContainer/LOADING]: Failed to create mod instance. ModID: optigui, class a.B\njava.lang.IllegalStateException: no\n" +
			// Every start of a large pack logs some of these.
			"[00:32:23] [main/WARN] [mixin/]: Error loading class: net/minecraft/client/Minecraft (java.lang.RuntimeException: Attempted to load class net/minecraft/client/Minecraft for invalid dist DEDICATED_SERVER)",
			[]string{"cause: fastquit only works on clients", "cause: optigui failed to load"}},
		{"Fabric, required by another", "java.lang.RuntimeException: Could not execute entrypoint stage 'main' due to errors, provided by 'lilac'!\n\tat net.minecraft.server.Main.main(Main.java:112)\n" +
			"Caused by: java.lang.RuntimeException: Cannot load class net.fabricmc.fabric.api.client.event.lifecycle.v1.ClientTickEvents$EndWorldTick in environment type SERVER",
			[]string{"cause: lilac only works on clients"}},
		{"a library of the game", "[mException in thread \"main\" java.lang.module.FindException: Module org.lwjgl not found, required by org.lwjgl.tinyexr",
			[]string{"cause: reforgedplaymod only works on clients"}},
		{"Fabric, missing", "\t - Mod 'Chipped' (chipped) 3.0.7 requires version 3.1.1 or later of athena, which is missing!\n" +
			"\t - Mod 'Conquest' (conquest) 1.7.0 recommends version 1.2 or later of ardagrass, which is missing!\n" +
			"\t - Mod 'Effect Limiter' (effect_limiter) 1.0.2 requires any version between 4.1.0 (inclusive) and 5 (exclusive) of s_lib, which is missing!\n" +
			"\t - Mod 'Soulmaster' (soulmaster) 1.1.0 requires version 4.1.1 or later of s_lib, which is missing!",
			[]string{"cause: chipped requires athena, which is missing", "cause: effect_limiter requires s_lib, which is missing"}},
		{"Quilt, missing", "Cabricality requires version [2.5.3, ∞) of equator, which is missing!", []string{"cause: cabricality requires equator, which is missing"}},
		{"Forge, missing", "\tMod ID: 'architectury', Requested by: 'dragonlib', Expected range: '[13,)', Actual version: '[MISSING]'", []string{"cause: dragonlib requires architectury, which is missing"}},
		// Mods and players write the log: only what the installed mods say is repeated.
		{"nothing that isn't installed", "Failed to create mod instance. ModID: sk-token-0123456789, class a.B\nFailed to create mod instance. ModID: minecraft, class a.B\n" +
			"\t - Mod 'Joe at 203.0.113.7' (joe) 1.0 requires any version of secret-token, which is missing!\n\t - Mod 'x' (x) 1.0 requires any version of odd, which is missing!", nil},
		{"nothing known", "[00:00:01] [main/ERROR]: Failed to start the minecraft server\njava.lang.NullPointerException", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := causes(strings.Split(c.log, "\n"), func() modpack.InstalledMods { return mods }); !slices.Equal(got, c.want) {
				t.Errorf("causes = %q, want %q", got, c.want)
			}
		})
	}
}
