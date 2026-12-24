package access

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/pumpkintoml"
)

// Pumpkin's /whitelist lasts until the next start and it words an answer of
// its own, so the agent keeps the switch in pumpkin.toml and must not report
// its own change as one made in game: the platform would undo it.
func TestPumpkinAccess(t *testing.T) {
	d := openDir(t, t.TempDir())
	if err := os.Mkdir(filepath.Join(d.Path, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, d.Path, "data/ops.json", []operator{{UUID: "853c80ef-3c37-49fd-aa49-938b674adae6", Name: "jeb_", Level: 4}})
	setSwitch := func(on bool) {
		t.Helper()
		if err := pumpkintoml.Save(d, map[string]any{"seed": "1", "white_list": on}); err != nil {
			t.Fatal(err)
		}
	}
	m := &Manager{Dir: d, Pumpkin: true, Resolver: resolver{"notch": "069a79f4-44e9-4726-a5be-fca90e38aaf5"}}

	// The owner's own allowlist and operators from before the platform managed
	// them stay. Reported any earlier, a platform that can't manage them on
	// Pumpkin would take them into a configuration it then refuses.
	setSwitch(true)
	none := &runtimev1.Access{Generation: 1}
	if keep := must(PumpkinAllowlist(d, none)); keep != nil {
		t.Fatalf("an unmanaged allowlist is set to %v", *keep)
	}
	if _, err := m.Prepare(t.Context(), none); err != nil {
		t.Fatal(err)
	}
	if r := m.Report(); r != nil {
		t.Fatalf("lists nobody manages are reported: %+v", r)
	}
	managed := &runtimev1.Access{Generation: 2, Operators: []runtimev1.Operator{{UUID: "069a79f4-44e9-4726-a5be-fca90e38aaf5", Name: "Notch", Level: 4}}}
	if keep := must(PumpkinAllowlist(d, managed)); keep != nil {
		t.Fatalf("adding an operator sets the allowlist to %v", *keep)
	}
	if _, err := m.Prepare(t.Context(), managed); err != nil {
		t.Fatal(err)
	}
	if r := m.Report(); r == nil || r.Error != "" || r.AllowlistEnabled == nil || !*r.AllowlistEnabled || len(r.OperatorsAdded) != 1 {
		t.Fatalf("report of the owner's lists: %+v", r)
	}

	con := &gameConsole{t: t, dir: filepath.Join(d.Path, "data"), opLevel: 4, pumpkin: true}
	apply := func(a *runtimev1.Access) {
		t.Helper()
		if err := m.ApplyLive(t.Context(), a, con, 4); err != nil {
			t.Fatal(err)
		}
	}
	apply(&runtimev1.Access{
		Generation: 3,
		Operators:  []runtimev1.Operator{{UUID: "069a79f4-44e9-4726-a5be-fca90e38aaf5", Name: "Notch", Level: 4}},
		Allowlist:  &runtimev1.Allowlist{Players: []runtimev1.Player{{Name: "Notch"}}},
	})
	if on, _ := pumpkinSwitch(d); on || !slices.Contains(con.cmds, "whitelist off") || !slices.Contains(con.cmds, "whitelist reload") {
		t.Errorf("white_list = %v after %q", on, con.cmds)
	}
	if got := playerNames(t, filepath.Join(d.Path, "data")); got != "Notch" {
		t.Errorf("data/whitelist.json lists %s", got)
	}
	if r := m.Report(); r == nil || r.Generation != 3 || r.AllowlistEnabled != nil || len(r.PlayersAdded)+len(r.PlayersRemoved)+len(r.OperatorsRemoved) != 0 {
		t.Errorf("the agent's own change is reported: %+v", r)
	}

	_, match := opStep{op: operator{Name: "jeb_"}}.command(true)
	if !match("Nothing changed. The player is already an operator") || match("12:00:00  INFO <jeb_> Made jeb_ a server operator") {
		t.Error("Pumpkin's answer to a repeated op is not understood, or chat passes for one")
	}

	// An allowlist removed from the spec turns off what the platform turned on.
	apply(&runtimev1.Access{Generation: 4, Allowlist: &runtimev1.Allowlist{Enabled: true}})
	if on, _ := pumpkinSwitch(d); !on {
		t.Error("the allowlist would be off at the next start")
	}
	if off := must(PumpkinAllowlist(d, &runtimev1.Access{Generation: 5})); off == nil || *off {
		t.Error("the platform's allowlist stays on once removed")
	}
}
