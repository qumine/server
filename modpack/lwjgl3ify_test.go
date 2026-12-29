package modpack

import (
	"errors"
	"strings"
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/dist"
)

func TestServerZipLwjgl3ify(t *testing.T) {
	const forge = "10.13.4.1614"
	mod := func(info string) string {
		return string(serverZip(t, "mcmod.info", info, "me/eigenraven/lwjgl3ify/Lwjgl3ify.class", "class"))
	}
	named := func(version string) string {
		return mod(`{"modListVersion": 2, "modList": [{"modid": "lwjgl3ify", "version": "` + version + `"}]}`)
	}
	r := newRepo(t)
	for name, tc := range map[string]struct {
		entries              []string
		exclude              []string
		loader, want, reason string
		// message is what someone who pinned the loader gets instead.
		message string
		game    string
	}{
		"Java 17 pack":             {entries: []string{"mods/lwjgl3ify-3.1.0.jar", named("3.1.0")}, want: forge + "+lwjgl3ify.3.1.0", message: "set the loader version to " + forge + "+lwjgl3ify.3.1.0"},
		"already pinned":           {entries: []string{"mods/lwjgl3ify-3.1.0.jar", named("3.1.0")}, loader: forge + "+lwjgl3ify.3.1.0", want: forge + "+lwjgl3ify.3.1.0"},
		"other version pinned":     {entries: []string{"mods/lwjgl3ify-2.1.16.jar", named("2.1.16")}, loader: forge + "+lwjgl3ify.3.1.0", want: forge + "+lwjgl3ify.2.1.16", message: "set the loader version"},
		"Java 8 pack on the pin":   {loader: forge + "+lwjgl3ify.3.1.0", want: forge, message: "set the loader version to " + forge},
		"Java 8 pack":              {want: forge},
		"renamed, older metadata":  {entries: []string{"mods/1.7.10/core.JAR", mod(`[{"modid":"lwjgl3ify","version":"2.1.9"}]`)}, want: forge + "+lwjgl3ify.2.1.9", message: "set the loader version"},
		"left out":                 {entries: []string{"mods/lwjgl3ify-3.1.0.jar", named("3.1.0")}, exclude: []string{"mods/lwjgl3ify-*"}, want: forge},
		"only its name":            {entries: []string{"mods/lwjgl3ify-3.1.0.jar", "no jar"}, want: forge},
		"a mod that works with it": {entries: []string{"mods/other.jar", mod(`[{"modid":"other","version":"3.1.0"}]`)}, want: forge},
		"another game":             {game: "1.12.2", entries: []string{"mods/lwjgl3ify-3.1.0.jar", named("3.1.0")}, want: forge},
		"unknown version":          {entries: []string{"mods/lwjgl3ify-9.0.0.jar", named("9.0.0")}, reason: agentv1.ReasonModpackIncompatible, message: "lwjgl3ify 9.0.0 is not supported"},
		"other Forge":              {entries: []string{"mods/lwjgl3ify-3.1.0.jar", named("3.1.0")}, loader: "10.13.4.1558", reason: agentv1.ReasonModpackIncompatible, message: "not supported with Forge 10.13.4.1558"},
		"malformed version":        {entries: []string{"mods/a-l.jar", named("3.1.0 -javaagent:x")}, reason: agentv1.ReasonModpackIncompatible, message: "invalid loader version"},
		"malformed pin":            {loader: forge + "+LWJGL3ify.3.1.0", reason: agentv1.ReasonModpackIncompatible, message: "invalid loader version"},
		"no version":               {entries: []string{"mods/l.jar", named("")}, reason: agentv1.ReasonModpackInvalid, message: "does not name one version"},
		"two copies":               {entries: []string{"mods/l.jar", named("3.1.0"), "mods/m.jar", named("2.1.9")}, reason: agentv1.ReasonModpackInvalid, message: "more than one lwjgl3ify"},
		"two descriptions": {entries: []string{"mods/l.jar", string(serverZip(t, "me/eigenraven/lwjgl3ify/A.class", "x", "mcmod.info", "[]", "mcmod.info", "[]"))},
			reason: agentv1.ReasonModpackInvalid, message: "more than one mcmod.info"},
		"huge description": {entries: []string{"mods/l.jar", mod("[" + strings.Repeat(" ", 2<<20) + "]")}, reason: agentv1.ReasonModpackInvalid, message: "larger than 1 MiB"},
		"ServerPackCreator": {entries: []string{"mods/lwjgl3ify-3.1.0.jar", named("3.1.0"), "manifest.json", `{"serverPackCreatorVersion":"6","minecraftVersion":"1.7.10","modloader":"Forge","modloaderVersion":"` + forge + `"}`},
			loader: forge + "+lwjgl3ify.3.1.0", want: forge + "+lwjgl3ify.3.1.0"},
	} {
		t.Run(name, func(t *testing.T) {
			b := serverZip(t, append(tc.entries, "mods/a.jar", "mod")...)
			spec := &runtimev1.Modpack{Format: runtimev1.ModpackServerZip, URL: r.put(strings.ReplaceAll(name, " ", "-")+".zip", b), Checksum: "sha512:" + sha512hex(b), Exclude: tc.exclude}
			sw := Software{Type: runtimev1.SoftwareForge, Version: "1.7.10", LoaderVersion: forge}
			if tc.loader != "" {
				sw.LoaderVersion = tc.loader
			}
			if tc.game != "" {
				sw.Version = tc.game
			}
			s, _ := newSyncer(t, r)
			sw.ResolveLoader = true
			plan, err := s.Check(t.Context(), spec, sw, nil)
			if tc.reason != "" {
				if e := wantReason(t, err, tc.reason); !strings.Contains(e.Error(), tc.message) {
					t.Errorf("got %q, want %q", e, tc.message)
				}
				if _, ok := errors.AsType[*dist.UnsupportedLwjgl3ifyError](err); ok != strings.Contains(tc.message, "not supported") {
					t.Errorf("%T", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer plan.Close()
			if plan.LoaderVersion != tc.want {
				t.Errorf("loader version %q, want %q", plan.LoaderVersion, tc.want)
			}
			// What was found installs with the same pin, and starts again from the cache.
			for range 2 {
				if err := s.Sync(t.Context(), spec, Software{Type: sw.Type, Version: sw.Version, LoaderVersion: plan.LoaderVersion}, nil); err != nil {
					t.Fatal(err)
				}
			}
			// An exact pin is never changed.
			sw.ResolveLoader = false
			s, _ = newSyncer(t, r)
			pinned, err := s.Check(t.Context(), spec, sw, nil)
			if tc.message == "" {
				if err != nil {
					t.Fatal(err)
				}
				pinned.Close()
				return
			}
			if e := wantReason(t, err, agentv1.ReasonModpackIncompatible); !strings.Contains(e.Error(), tc.message) {
				t.Errorf("got %q, want %q", e, tc.message)
			}
		})
	}
}

func TestFinder(t *testing.T) {
	want := string(lwjgl3ifyClasses)
	for _, text := range []string{want, "xx" + want + "yy", "me/eigenraven/lwjgl3if" + want, want[:5] + want[1:], strings.Repeat("me/", 40)} {
		for size := 1; size <= len(text); size++ {
			f := &finder{want: lwjgl3ifyClasses}
			for rest := text; rest != ""; {
				n := min(size, len(rest))
				_, _ = f.Write([]byte(rest[:n]))
				rest = rest[n:]
			}
			if f.found != strings.Contains(text, want) {
				t.Fatalf("%q in writes of %d bytes: %t", text, size, f.found)
			}
		}
	}
}
