package access

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/props"
)

// gameConsole answers like fakeConsole and changes the files like the
// server: op and deop save ops.json, whitelist on|off saves white-list.
type gameConsole struct {
	t       *testing.T
	dir     string
	opLevel int32
	pumpkin bool // answers have no prefix, and the switch lasts until the next start
	cmds    []string
}

func (c *gameConsole) Command(l string) error {
	c.cmds = append(c.cmds, l)
	switch l {
	case "whitelist on", "whitelist off":
		if c.pumpkin {
			return nil
		}
		setWhitelist(c.t, c.dir, strconv.FormatBool(l == "whitelist on"))
	}
	return nil
}

func (c *gameConsole) WaitForLine(_ context.Context, cmd string, match func(string) bool) (string, bool, error) {
	c.cmds = append(c.cmds, cmd)
	verb, name, _ := strings.Cut(cmd, " ")
	ops := readOps(c.t, c.dir)
	i := slices.IndexFunc(ops, func(o operator) bool { return strings.EqualFold(o.Name, name) })
	msg := "Made " + name + " no longer a server operator"
	switch {
	case verb == "op" && i >= 0:
		msg = "Nothing changed. The player already is an operator"
	case verb == "op":
		ops = append(ops, operator{UUID: accounts[strings.ToLower(name)], Name: name, Level: c.opLevel})
		msg = "Made " + name + " a server operator"
	case i < 0:
		msg = "Nothing changed. The player is not an operator"
	default:
		ops = slices.Delete(ops, i, i+1)
	}
	writeFile(c.t, c.dir, opsFile, ops)
	line := "[12:00:00] [Server thread/INFO]: " + msg
	if c.pumpkin {
		line = msg
	}
	if !match(line) {
		c.t.Fatalf("%s: answer %q does not match", cmd, line)
	}
	return line, true, nil
}

func writeFile(t *testing.T, dir, name string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func setWhitelist(t *testing.T, dir, v string) {
	t.Helper()
	path := filepath.Join(dir, "server.properties")
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	p := props.Parse(data)
	p.Set("white-list", v)
	if err := os.WriteFile(path, p.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// inGame edits the lists like in-game commands do while the server runs.
func inGame(t *testing.T, dir string, ops func([]operator) []operator, players func([]player) []player) {
	t.Helper()
	if ops != nil {
		writeFile(t, dir, opsFile, ops(readOps(t, dir)))
	}
	if players != nil {
		writeFile(t, dir, whitelistFile, players(readPlayers(t, dir)))
	}
}

func without[T interface{ key() string }](u string) func([]T) []T {
	return func(list []T) []T {
		return slices.DeleteFunc(list, func(x T) bool { return x.key() == uuidKey(u) })
	}
}

func with[T any](x T) func([]T) []T { return func(list []T) []T { return append(list, x) } }

// spec lists Notch as an operator and jeb_ on the enabled allowlist.
func spec(gen int64) *runtimev1.Access {
	return &runtimev1.Access{
		Generation: gen,
		Operators:  []runtimev1.Operator{{UUID: uNotch, Name: "Notch", Level: 4}},
		Allowlist:  &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{{Name: "jeb_", UUID: uJeb}}},
	}
}

func opNames(t *testing.T, dir string) string {
	return names(readOps(t, dir), func(o operator) string { return o.Name })
}

func playerNames(t *testing.T, dir string) string {
	return names(readPlayers(t, dir), func(p player) string { return p.Name })
}

func TestPrepareSameGenerationKeepsInGameChanges(t *testing.T) {
	dir := t.TempDir()
	if _, err := (&Manager{Dir: openDir(t, dir)}).Prepare(t.Context(), spec(5)); err != nil {
		t.Fatal(err)
	}
	// In game: /deop Notch, /op Dinnerbone, /whitelist remove jeb_.
	inGame(t, dir, func(ops []operator) []operator {
		return with(operator{UUID: uDinn, Name: "Dinnerbone", Level: 4})(without[operator](uNotch)(ops))
	}, without[player](uJeb))

	if _, err := (&Manager{Dir: openDir(t, dir)}).Prepare(t.Context(), spec(5)); err != nil {
		t.Fatal(err)
	}
	if got := opNames(t, dir); got != "Dinnerbone" {
		t.Errorf("same generation: ops = %s, want the in-game state", got)
	}
	if got := playerNames(t, dir); got != "" {
		t.Errorf("same generation: whitelist = %s, want the in-game state", got)
	}

	// A new generation re-asserts the lists; Dinnerbone was never listed.
	if _, err := (&Manager{Dir: openDir(t, dir)}).Prepare(t.Context(), spec(6)); err != nil {
		t.Fatal(err)
	}
	if got := opNames(t, dir); got != "Dinnerbone,Notch" {
		t.Errorf("new generation: ops = %s", got)
	}
	if got := playerNames(t, dir); got != "jeb_" {
		t.Errorf("new generation: whitelist = %s", got)
	}
}

func TestPrepareReassertsAtGenerationZero(t *testing.T) {
	dir := t.TempDir()
	// Generation 0 (the standalone chart), twice: re-asserted each time.
	for range 2 {
		if _, err := (&Manager{Dir: openDir(t, dir)}).Prepare(t.Context(), spec(0)); err != nil {
			t.Fatal(err)
		}
		if got := opNames(t, dir) + "/" + playerNames(t, dir); got != "Notch/jeb_" {
			t.Errorf("generation 0: %s", got)
		}
		inGame(t, dir, without[operator](uNotch), without[player](uJeb))
	}
}

func TestPrepareAfterALiveDeop(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after func([]operator) []operator // in game, around the deop
		want          string
	}{
		{"opped again in game", nil, with(operator{UUID: uNotch, Name: "Notch", Level: 4}), "Notch"},
		// The server does not know the account by its name.
		{"deop missed the account", func(ops []operator) []operator { ops[0].Name = "Old"; return ops }, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			m := &Manager{Dir: openDir(t, dir), Resolver: accounts}
			if _, err := m.Prepare(t.Context(), spec(1)); err != nil {
				t.Fatal(err)
			}
			inGame(t, dir, tc.before, nil)
			c := &gameConsole{t: t, dir: dir, opLevel: 4}
			if err := m.ApplyLive(t.Context(), &runtimev1.Access{Generation: 2}, c, 4); err != nil {
				t.Fatal(err)
			}
			inGame(t, dir, tc.after, nil)
			if _, err := (&Manager{Dir: openDir(t, dir)}).Prepare(t.Context(), &runtimev1.Access{Generation: 3}); err != nil {
				t.Fatal(err)
			}
			if got := opNames(t, dir); got != tc.want {
				t.Errorf("ops = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSameGenerationAddsNewlyResolvedPlayers(t *testing.T) {
	dir := t.TempDir()
	a := &runtimev1.Access{Generation: 2, Allowlist: &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{
		{Name: "Notch", UUID: uNotch}, {Name: "jeb_"},
	}}}
	retry, err := (&Manager{Dir: openDir(t, dir), Resolver: resolver{"jeb_": ""}}).Prepare(t.Context(), a)
	if err != nil || !retry {
		t.Fatalf("Prepare = %v, %v, want a retry", retry, err)
	}
	inGame(t, dir, nil, without[player](uNotch))

	// At the start: the lookup works now.
	if _, err := (&Manager{Dir: openDir(t, dir), Resolver: accounts}).Prepare(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if got := playerNames(t, dir); got != "jeb_" {
		t.Errorf("whitelist = %s, want jeb_ added and Notch still removed", got)
	}

	// Live, the retry of the same file.
	dir = t.TempDir()
	if _, err := (&Manager{Dir: openDir(t, dir), Resolver: resolver{"jeb_": ""}}).Prepare(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	inGame(t, dir, nil, without[player](uNotch))
	c := &gameConsole{t: t, dir: dir, opLevel: 4}
	if err := (&Manager{Dir: openDir(t, dir), Resolver: accounts}).ApplyLive(t.Context(), a, c, 4); err != nil {
		t.Fatal(err)
	}
	if got := playerNames(t, dir); got != "jeb_" {
		t.Errorf("live: whitelist = %s, want jeb_ added and Notch still removed", got)
	}
	if got := strings.Join(c.cmds, "|"); got != "whitelist reload" {
		t.Errorf("live: commands = %s", got)
	}
}

func TestApplyLiveReassertsOnlyANewGeneration(t *testing.T) {
	for _, tc := range []struct {
		name string
		gen  int64
	}{
		{"next generation", 2},
		{"generation 0", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			m := &Manager{Dir: openDir(t, dir), Resolver: accounts}
			first := spec(1)
			if tc.gen == 0 {
				first = spec(0)
			}
			if _, err := m.Prepare(t.Context(), first); err != nil {
				t.Fatal(err)
			}
			c := &gameConsole{t: t, dir: dir, opLevel: 4}
			// In game: /deop Notch, /whitelist remove jeb_, /whitelist off.
			inGame(t, dir, without[operator](uNotch), without[player](uJeb))
			setWhitelist(t, dir, "false")

			if tc.gen != 0 {
				if err := m.ApplyLive(t.Context(), spec(1), c, 4); err != nil {
					t.Fatal(err)
				}
				if len(c.cmds) != 0 {
					t.Errorf("same generation sent %v", c.cmds)
				}
				// Valid empty lists can exceed the status report's read budget.
				for _, name := range []string{opsFile, whitelistFile} {
					if err := os.WriteFile(filepath.Join(dir, name), []byte("[]"+strings.Repeat(" ", maxListBytes)), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := m.ApplyLive(t.Context(), spec(tc.gen), c, 4); err != nil {
				t.Fatal(err)
			}
			if got, want := strings.Join(c.cmds, "|"), "whitelist reload|whitelist on|op Notch"; got != want {
				t.Errorf("commands = %s\nwant       %s", got, want)
			}
			if got := opNames(t, dir) + "/" + playerNames(t, dir); got != "Notch/jeb_" {
				t.Errorf("lists = %s", got)
			}
		})
	}
}

func TestApplyLiveAdvancesTheGenerationOnlyWhenExact(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{Dir: openDir(t, dir), Resolver: accounts}
	if _, err := m.Prepare(t.Context(), spec(1)); err != nil {
		t.Fatal(err)
	}
	c := &gameConsole{t: t, dir: dir, opLevel: 4}
	// jeb_ at level 2 cannot be applied live with op-permission-level 4.
	a := spec(2)
	a.Operators = append(a.Operators, runtimev1.Operator{UUID: uJeb, Name: "jeb_", Level: 2})
	if err := m.ApplyLive(t.Context(), a, c, 4); err != nil {
		t.Fatal(err)
	}
	if r := m.Report(); r == nil || r.Generation != 1 || len(r.OperatorsRemoved) != 0 {
		t.Errorf("after an inexact apply: %+v, want generation 1 and no removal", r)
	}
	// The next start writes the level.
	if _, err := (&Manager{Dir: openDir(t, dir)}).Prepare(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if r := m.Report(); r == nil || r.Generation != 2 || len(r.OperatorsRemoved)+len(r.OperatorsAdded) != 0 {
		t.Errorf("after the start: %+v", r)
	}

	// Exact: op grants the listed level, and jeb_ has his already.
	a.Generation = 3
	a.Operators = append(a.Operators, runtimev1.Operator{UUID: uDinn, Name: "Dinnerbone", Level: 4})
	c.cmds = nil
	if err := (&Manager{Dir: openDir(t, dir), Resolver: accounts}).ApplyLive(t.Context(), a, c, 4); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.cmds, "|"); got != "op Dinnerbone" {
		t.Errorf("commands = %s", got)
	}
	if r := m.Report(); !same(r, agentv1.AccessReport{Generation: 3}) {
		t.Errorf("after an exact apply: %+v, want generation 3 in sync", r)
	}
}

// same compares reports by their JSON.
func same(r *agentv1.AccessReport, want agentv1.AccessReport) bool {
	if r == nil {
		return false
	}
	a, _ := json.Marshal(r)
	b, _ := json.Marshal(want)
	return string(a) == string(b)
}

func TestReport(t *testing.T) {
	const (
		uLow  = "11111111-1111-1111-1111-111111111111"
		uGone = "22222222-2222-2222-2222-222222222222"
	)
	dir := t.TempDir()
	m := &Manager{Dir: openDir(t, dir), Resolver: accounts}
	if r := m.Report(); r != nil {
		t.Errorf("before Prepare: %+v", r)
	}
	a := &runtimev1.Access{
		Generation: 7,
		Operators: []runtimev1.Operator{
			{UUID: uNotch, Name: "Notch", Level: 4},
			{UUID: uLow, Name: "Low", Level: 2},
			{UUID: uGone, Name: "Gone", Level: 4},
		},
		Allowlist: &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{
			{Name: "Notch", UUID: uNotch}, {Name: "jeb_"}, {Name: "nobody"}, {Name: "Gone", UUID: uGone},
		}},
	}
	if _, err := m.Prepare(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	setWhitelist(t, dir, "true")
	if r := m.Report(); !same(r, agentv1.AccessReport{Generation: 7}) {
		t.Errorf("in sync: %+v", r)
	}

	// In game: Low to level 3, Gone deopped, Dinnerbone opped (UUID
	// written in upper case), invalid entries, jeb_ and Gone removed from
	// the allowlist, Dinnerbone added, allowlist off.
	inGame(t, dir, func(ops []operator) []operator {
		ops = without[operator](uGone)(ops)
		for i := range ops {
			if ops[i].Name == "Low" {
				ops[i].Level = 3
			}
		}
		return append(ops,
			operator{UUID: strings.ToUpper(strings.ReplaceAll(uDinn, "-", "")), Name: "Dinnerbone", Level: 4, BypassesPlayerLimit: true},
			operator{UUID: "not-a-uuid", Name: "Bad", Level: 4},
			operator{UUID: "33333333-3333-3333-3333-333333333333", Name: "Zero", Level: 0},
			operator{UUID: "44444444-4444-4444-4444-444444444444", Name: "bad name!", Level: 4},
		)
	}, func(ps []player) []player {
		ps = without[player](uGone)(without[player](uJeb)(ps))
		return append(ps, player{UUID: uDinn, Name: "Dinnerbone"}, player{Name: "NoUUID"})
	})
	setWhitelist(t, dir, "false")
	want := agentv1.AccessReport{
		Generation: 7,
		OperatorsAdded: []agentv1.AccessOperator{
			{UUID: uLow, Name: "Low", Level: 3},
			{UUID: uDinn, Name: "Dinnerbone", Level: 4, BypassesPlayerLimit: true},
		},
		OperatorsRemoved: []agentv1.AccessPlayer{{UUID: uGone, Name: "Gone"}},
		PlayersAdded:     []agentv1.AccessPlayer{{UUID: uDinn, Name: "Dinnerbone"}},
		// nobody (no account) is never reported removed.
		PlayersRemoved:   []agentv1.AccessPlayer{{UUID: uJeb, Name: "jeb_"}, {UUID: uGone, Name: "Gone"}},
		AllowlistEnabled: new(false),
		Invalid:          4,
	}
	if r := m.Report(); !same(r, want) {
		got, _ := json.Marshal(r)
		t.Errorf("drift:\n%s", got)
	}
	// Another Manager on the same directory reads the same.
	if r := (&Manager{Dir: openDir(t, dir)}).Report(); !same(r, want) {
		t.Errorf("from a new Manager: %+v", r)
	}
}

func TestReportCapsAdditionsOnly(t *testing.T) {
	dir := t.TempDir()
	var listed []runtimev1.Player
	for i := range 40 {
		listed = append(listed, runtimev1.Player{Name: fmt.Sprintf("p%d", i), UUID: fmt.Sprintf("00000000-0000-0000-0000-%012d", i)})
	}
	m := &Manager{Dir: openDir(t, dir)}
	if _, err := m.Prepare(t.Context(), &runtimev1.Access{Generation: 1, Allowlist: &runtimev1.Allowlist{Enabled: true, Players: listed}}); err != nil {
		t.Fatal(err)
	}
	var added []player
	for i := range 33 {
		added = append(added, player{Name: fmt.Sprintf("q%d", i), UUID: fmt.Sprintf("00000000-0000-0000-0001-%012d", i)})
	}
	var ops []operator
	for i := range 34 {
		ops = append(ops, operator{Name: fmt.Sprintf("o%d", i), UUID: fmt.Sprintf("00000000-0000-0000-0002-%012d", i), Level: 4})
	}
	writeFile(t, dir, whitelistFile, added)
	writeFile(t, dir, opsFile, ops)
	r := m.Report()
	if r == nil {
		t.Fatal("no report")
	}
	if len(r.PlayersAdded) != 32 || len(r.OperatorsAdded) != 32 || r.MoreAdded != 3 || len(r.PlayersRemoved) != 40 {
		t.Fatalf("report: %d players added, %d operators added, %d more, %d removed", len(r.PlayersAdded), len(r.OperatorsAdded), r.MoreAdded, len(r.PlayersRemoved))
	}
	if r.PlayersAdded[31].Name != "q31" || r.PlayersRemoved[39].Name != "p39" {
		t.Errorf("order: %+v %+v", r.PlayersAdded[31], r.PlayersRemoved[39])
	}
}

// access.json holds the allowlist twice, so it outgrows the lists' limit
// first.
func TestReportLargeState(t *testing.T) {
	var listed []runtimev1.Player
	for i := range 5500 {
		listed = append(listed, runtimev1.Player{Name: fmt.Sprintf("player%05d", i), UUID: fmt.Sprintf("00000000-0000-0000-0000-%012d", i)})
	}
	m := &Manager{Dir: openDir(t, t.TempDir())}
	if _, err := m.Prepare(t.Context(), &runtimev1.Access{Generation: 1, Allowlist: &runtimev1.Allowlist{Players: listed}}); err != nil {
		t.Fatal(err)
	}
	if r := m.Report(); !same(r, agentv1.AccessReport{Generation: 1}) {
		t.Errorf("report: %+v", r)
	}
}

func TestReportErrors(t *testing.T) {
	for _, tc := range []struct {
		name, file, body, want string
	}{
		{"unparsable ops.json", opsFile, `[{"uuid":`, "ops.json"},
		{"whitelist.json over 1 MiB", whitelistFile, "[" + strings.Repeat(" ", 1<<20) + "]", "whitelist.json"},
		{"missing ops.json", opsFile, "", "ops.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			m := &Manager{Dir: openDir(t, dir)}
			if _, err := m.Prepare(t.Context(), spec(1)); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, tc.file)
			var err error
			if tc.body == "" {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, []byte(tc.body), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			r := m.Report()
			if r == nil || !strings.Contains(r.Error, tc.want) || r.OperatorsRemoved != nil || r.PlayersRemoved != nil || r.Generation != 1 {
				t.Errorf("report: %+v", r)
			}
			// Report never moves a file aside.
			if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
				t.Errorf("%s.bak: %v", tc.file, err)
			}
		})
	}
}

func TestReportRefreshesAfterAChange(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{Dir: openDir(t, dir)}
	if _, err := m.Prepare(t.Context(), spec(1)); err != nil {
		t.Fatal(err)
	}
	if r := m.Report(); r == nil || len(r.OperatorsRemoved) != 0 {
		t.Fatalf("report: %+v", r)
	}
	path := filepath.Join(dir, opsFile)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	lowered := strings.Replace(string(must(os.ReadFile(path))), `"level": 4`, `"level": 3`, 1)
	if err := os.WriteFile(path, []byte(lowered), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fi.ModTime().Add(time.Second), fi.ModTime().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if r := m.Report(); r == nil || len(r.OperatorsAdded) != 1 || r.OperatorsAdded[0].Level != 3 {
		t.Errorf("not refreshed: %+v", r)
	}
	writeFile(t, dir, opsFile, []operator{})
	if r := m.Report(); r == nil || len(r.OperatorsRemoved) != 1 {
		t.Errorf("not refreshed: %+v", r)
	}
	// The report is a copy.
	r := m.Report()
	r.OperatorsRemoved[0].Name = "changed"
	if r2 := m.Report(); r2.OperatorsRemoved[0].Name != "Notch" {
		t.Errorf("cache shared with the caller: %+v", r2)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
