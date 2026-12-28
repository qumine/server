package access

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

// Before 1.7.6 the lists hold names, and an operator has every permission.
func TestListsOfNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		write := func(name, data string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		check := func(when, ops, list string) {
			t.Helper()
			for name, want := range map[string]string{"ops.txt": ops, "white-list.txt": list} {
				got, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil || strings.Join(strings.Fields(string(got)), " ") != want {
					t.Errorf("%s: %s = %q, %v; want %q", when, name, got, err, want)
				}
			}
		}
		write("ops.txt", "ingame\n")
		m := &Manager{Dir: openDir(t, dir), Resolver: accounts, Names: true}
		if _, err := m.Prepare(t.Context(), &runtimev1.Access{Generation: 1,
			Operators: []runtimev1.Operator{
				{UUID: uNotch, Name: "Notch", Level: 4, BypassesPlayerLimit: true},
				{UUID: uDinn, Name: "Dinnerbone", Level: 2}, // would get every permission
				{UUID: uDinn, Name: "jeb_", Level: 4},       // jeb_ is another account's name now
			},
			Allowlist: &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{{UUID: uNotch, Name: "Notch"}, {Name: "jeb_"}}},
		}); err != nil {
			t.Fatal(err)
		}
		check("start", "ingame notch", "notch jeb_")
		if r := m.Report(); r.Error != "" || r.Generation != 1 || len(r.OperatorsAdded)+len(r.OperatorsRemoved)+len(r.PlayersAdded)+len(r.PlayersRemoved) != 0 || r.Invalid != 1 {
			t.Errorf("report after the start = %+v, want only the unknown in-game operator", r)
		}

		// In game: Notch loses their rights, and jeb_, whose account is known, gets them.
		write("ops.txt", "ingame\njeb_\n")
		if r := m.Report(); len(r.OperatorsAdded) != 1 || r.OperatorsAdded[0].UUID != uJeb || len(r.OperatorsRemoved) != 1 || r.OperatorsRemoved[0].Name != "Notch" {
			t.Errorf("report after changes in game = %+v", r)
		}

		// A live change sets Notch again, and takes jeb_ off the allowlist.
		c := &fakeConsole{answers: map[string]string{"op Notch": "Opped Notch"}}
		next := &runtimev1.Access{Generation: 2, Operators: []runtimev1.Operator{{UUID: uNotch, Name: "Notch", Level: 4}},
			Allowlist: &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{{UUID: uNotch, Name: "Notch"}}}}
		if err := m.ApplyLive(t.Context(), next, c, 4); err != nil || strings.Join(c.cmds, "|") != "whitelist reload|op Notch" {
			t.Errorf("sent %q, %v", c.cmds, err)
		}
		check("live", "ingame jeb_", "notch") // the fake server does not write ops.txt

		// While Mojang does not answer, nobody new becomes an operator.
		m = &Manager{Dir: openDir(t, dir), Resolver: resolver{"notch": "", "dinnerbone": ""}, Names: true}
		last := &runtimev1.Access{Generation: 3, Operators: []runtimev1.Operator{{UUID: uNotch, Name: "Notch", Level: 4}, {UUID: uDinn, Name: "Dinnerbone", Level: 4}}}
		if retry, err := m.Prepare(t.Context(), last); err != nil || !retry {
			t.Errorf("retry = %v, %v", retry, err)
		}
		check("lookup failed", "ingame jeb_ notch", "")
		m.Resolver = accounts
		c = &fakeConsole{answers: map[string]string{"op Dinnerbone": "Opped Dinnerbone"}}
		if err := m.ApplyLive(t.Context(), last, c, 4); err != nil || strings.Join(c.cmds, "|") != "op Dinnerbone" {
			t.Errorf("retry sent %q, %v", c.cmds, err)
		}
		if r := m.Report(); r.Generation != 3 {
			t.Errorf("generation %d after the retry", r.Generation)
		}
	})
}

// Since 1.7.6 the game adds a list of names an older version left to its own.
func TestUpgradeDropsRemovedNames(t *testing.T) {
	dir := t.TempDir()
	old := &Manager{Dir: openDir(t, dir), Resolver: accounts, Names: true}
	if _, err := old.Prepare(t.Context(), &runtimev1.Access{Generation: 1,
		Operators: []runtimev1.Operator{{UUID: uNotch, Name: "Notch", Level: 4}, {UUID: uJeb, Name: "jeb_", Level: 4}},
		Allowlist: &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{{UUID: uNotch, Name: "Notch"}, {UUID: uJeb, Name: "jeb_"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ops.txt"), []byte("notch\njeb_\ningame\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &Manager{Dir: openDir(t, dir), Resolver: accounts}
	if _, err := m.Prepare(t.Context(), &runtimev1.Access{Generation: 2,
		Operators: []runtimev1.Operator{{UUID: uJeb, Name: "jeb_", Level: 4}},
		Allowlist: &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{{UUID: uJeb, Name: "jeb_"}}},
	}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"ops.txt": "jeb_\ningame\n", "white-list.txt": "jeb_\n"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if ops := readOps(t, dir); len(ops) != 1 || ops[0].Name != "jeb_" {
		t.Errorf("ops.json = %+v", ops)
	}
}

// An operator whose name isn't theirs any more is left out of a list of names.
// In a record that may be another server's, one is missing for other reasons.
func TestClaimOfMissingOperators(t *testing.T) {
	d := openDir(t, t.TempDir())
	id := Identity{Server: "a", Host: "survival-0"}
	listed := &runtimev1.Access{Generation: 1, Operators: []runtimev1.Operator{{UUID: uNotch, Name: "Notch", Level: 4}}}
	start := func(a *runtimev1.Access, id Identity, accounts resolver) (asserted bool, ops string) {
		t.Helper()
		m := &Manager{Dir: d, Names: true, Resolver: accounts}
		if err := m.Claim(a, id); err != nil {
			t.Fatal(err)
		}
		asserted = !m.unchanged(a)
		if _, err := m.Prepare(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		return asserted, string(must(os.ReadFile(filepath.Join(d.Path, opsNamesFile))))
	}
	start(&runtimev1.Access{Generation: 1}, Identity{}, nil) // as by an older runtime
	if asserted, ops := start(listed, id, resolver{"notch": uNotch}); !asserted || ops != "notch\n" {
		t.Errorf("over an unknown server's record: asserted %v, operators %q", asserted, ops)
	}
	listed.Generation = 2
	if _, ops := start(listed, id, resolver{"notch": uJeb}); ops != "" {
		t.Errorf("the name's new owner is an operator: %q", ops)
	}
	if asserted, _ := start(listed, id, nil); asserted {
		t.Error("this server's own record doesn't stand")
	}
}
