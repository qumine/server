package access

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
)

// bedrockGame behaves like Bedrock Dedicated Server 1.26.71.1 with real
// accounts: it keeps its own copy of the lists until a reload, adds the XUID
// at the first join, compares names exactly, and kicks nobody by itself.
type bedrockGame struct {
	t         *testing.T
	dir       string
	list      []allowed
	perms     []permission
	on        bool
	online    map[string]string
	cmds      []string
	beforeCmd func(cmd string)
}

func (g *bedrockGame) read(name string, v any) {
	g.t.Helper()
	b, err := os.ReadFile(filepath.Join(g.dir, name))
	if err != nil {
		g.t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		g.t.Fatal(err)
	}
}

func (g *bedrockGame) reload() {
	g.list, g.perms = nil, nil
	g.read(allowlistFile, &g.list)
	g.read(permissionsFile, &g.perms)
}

func (g *bedrockGame) join(name, xuid string) bool {
	if g.on {
		i := slices.IndexFunc(g.list, func(a allowed) bool { return a.XUID == xuid || a.XUID == "" && a.Name == name })
		if i < 0 {
			return false
		}
		g.list[i].Name, g.list[i].XUID = name, xuid
		writeFile(g.t, g.dir, allowlistFile, g.list)
	}
	g.online[xuid] = name
	return true
}

func (g *bedrockGame) Command(cmd string) error {
	g.cmds = append(g.cmds, cmd)
	xuid, ok := strings.CutPrefix(cmd, `kick "`)
	if !ok {
		g.t.Fatalf("unexpected command %s", cmd)
	}
	xuid, _, _ = strings.Cut(xuid, `"`)
	delete(g.online, xuid)
	return nil
}

func (g *bedrockGame) WaitForLine(_ context.Context, cmd string, match func(string) bool) (string, bool, error) {
	if g.beforeCmd != nil {
		g.beforeCmd(cmd)
	}
	g.cmds = append(g.cmds, cmd)
	answer := ""
	switch cmd {
	case "allowlist reload":
		g.list = nil
		g.read(allowlistFile, &g.list)
		answer = "Allowlist reloaded from file."
	case "permission reload":
		g.perms = nil
		g.read(permissionsFile, &g.perms)
		answer = "Ops reloaded from file."
	case "allowlist on", "allowlist off":
		g.on = cmd == "allowlist on"
		answer = map[bool]string{true: "Turned on the allowlist", false: "Turned off the allowlist"}[g.on]
	}
	line := "[2026-12-26 01:28:57:443 INFO] " + answer
	if !match(line) {
		return "", true, context.DeadlineExceeded
	}
	return line, true, nil
}

func bedrockAccess(gen int64, ops, players []runtimev1.BedrockPlayer) *runtimev1.Access {
	return &runtimev1.Access{Generation: gen, Bedrock: &runtimev1.BedrockAccess{Operators: ops,
		Allowlist: &runtimev1.BedrockAllowlist{Enabled: true, Players: players}}}
}

func TestBedrockAccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		d, err := datadir.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		g := &bedrockGame{t: t, dir: dir, online: map[string]string{}}
		m := &BedrockManager{Dir: d, Online: func() map[string]string { return g.online }}
		live := func(a *runtimev1.Access) {
			t.Helper()
			if err := m.ApplyLive(t.Context(), a, g); err != nil {
				t.Fatal(err)
			}
		}
		check := func(what, list, perms string) {
			t.Helper()
			g.reload()
			var l, p []string
			for _, a := range g.list {
				l = append(l, a.Name+"/"+a.XUID)
			}
			for _, a := range g.perms {
				p = append(p, a.XUID+"="+a.Permission)
			}
			if got := strings.Join(l, " "); got != list {
				t.Errorf("%s: allowlist %q, want %q", what, got, list)
			}
			if got := strings.Join(p, " "); got != perms {
				t.Errorf("%s: permissions %q, want %q", what, got, perms)
			}
		}
		type players = []runtimev1.BedrockPlayer

		// The owner's own entries, before anyone managed the lists. BDS
		// writes null for an empty allowlist.
		writeFile(t, dir, permissionsFile, []permission{{"visitor", "9"}, {"operator", "8"}})
		writeFile(t, dir, allowlistFile, nil)
		if err := m.Prepare(&runtimev1.Access{}); err != nil {
			t.Fatal(err)
		}
		live(&runtimev1.Access{Generation: 1})
		check("unmanaged", "", "9=visitor 8=operator")
		if len(g.cmds) > 0 {
			t.Fatalf("unmanaged server got %v", g.cmds)
		}

		// Before the start: operators are on the allowlist too.
		first := bedrockAccess(2, players{{XUID: "1", Name: "Op One"}}, players{{Name: "Bob"}, {XUID: "3", Name: "Cy"}, {Name: "op one"}})
		if err := m.Prepare(first); err != nil {
			t.Fatal(err)
		}
		check("prepared", "Op One/1 Bob/ Cy/3", "9=visitor 8=operator 1=operator")
		g.on = true
		if g.join("bob", "2") || !g.join("Bob", "2") || !g.join("Op One", "1") || !g.join("Cy", "3") {
			t.Fatal("the wrong players joined")
		}
		if err := m.Learn(); err != nil {
			t.Fatal(err)
		}

		// Bob renamed, and someone else took the name. The entry stays Bob's.
		delete(g.online, "2")
		g.join("Bobby", "2")
		second := bedrockAccess(3, nil, players{{Name: "Bob"}, {Name: "Dee"}})
		live(second)
		check("live", "Bobby/2 Dee/", "9=visitor 8=operator")
		if len(g.online) != 1 || g.online["2"] == "" || g.join("Bob", "5") {
			t.Errorf("online after a removal: %v", g.online)
		}

		// In-game changes stand until the next generation.
		g.list = append(g.list[:0:0], allowed{Name: "Guest", XUID: "7"})
		writeFile(t, dir, allowlistFile, g.list)
		g.cmds = nil
		live(second)
		if err := m.Prepare(second); err != nil {
			t.Fatal(err)
		}
		check("same generation", "Guest/7", "9=visitor 8=operator")
		if len(g.cmds) > 0 {
			t.Errorf("same generation sent %v", g.cmds)
		}

		// A player joins between the write and the reload, and the server
		// saves its older copy.
		once := true
		g.beforeCmd = func(cmd string) {
			if cmd == "allowlist reload" && once {
				once = false
				writeFile(t, dir, allowlistFile, []allowed{{Name: "Guest", XUID: "7"}, {Name: "Dee", XUID: "4"}})
			}
		}
		live(bedrockAccess(4, players{{XUID: "4", Name: "Dee"}}, players{{XUID: "6", Name: "Eve"}}))
		check("after a race", "Guest/7 Dee/4 Eve/6", "9=visitor 8=operator 4=operator")
		if r := m.Report(); r.Generation != 4 || r.Error != "" || len(r.Allowlist) != 3 || len(r.Operators) != 2 || r.Operators[1].Name != "Dee" {
			t.Errorf("report %+v", r)
		}

		// Without the section, only what the runtime added goes.
		live(&runtimev1.Access{Generation: 5})
		check("no longer managed", "Guest/7", "9=visitor 8=operator")
		if g.on {
			t.Error("the allowlist stayed on")
		}
	})
}

// A change counts as applied only once the server read it and nobody who
// lost access is left.
func TestBedrockAccessRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		d, err := datadir.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		stuck := map[string]string{"2": "Bob"}
		m := &BedrockManager{Dir: d, Online: func() map[string]string { return stuck }}
		g := &bedrockGame{t: t, dir: dir, online: map[string]string{}}
		a := bedrockAccess(1, nil, nil)
		if err := m.ApplyLive(t.Context(), a, g); err == nil {
			t.Fatal("applied with an unlisted player online")
		}
		kicks := 0
		for _, c := range g.cmds {
			if strings.HasPrefix(c, `kick "2" `) {
				kicks++
			}
		}
		stuck = nil
		if err := m.ApplyLive(t.Context(), a, g); err != nil || kicks < 2 || m.st.AppliedGeneration != 1 {
			t.Fatal(fmt.Sprint(err, kicks, m.st.AppliedGeneration))
		}
	})
}
