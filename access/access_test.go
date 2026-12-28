package access

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
)

const (
	uNotch = "069a79f4-44e9-4726-a5be-fca90e38aaf5"
	uJeb   = "853c80ef-3c37-49fd-aa49-938b674adae6"
	uDinn  = "61699b2e-d327-4a01-9f1e-0ea8c3f06bc6"
)

type fakeConsole struct {
	cmds []string
	fail string // this command fails, like a write to a stalled stdin
	// answers replaces the server's answer to a command.
	answers map[string]string
	// sent, if set, runs once a command reached the server.
	sent func(cmd string)
}

func (c *fakeConsole) Command(l string) error {
	c.cmds = append(c.cmds, l)
	if l == c.fail {
		return errors.New("write timeout")
	}
	return nil
}

// WaitForLine answers op and deop like the server.
func (c *fakeConsole) WaitForLine(ctx context.Context, cmd string, match func(string) bool) (string, bool, error) {
	if err := c.Command(cmd); err != nil {
		return "", false, err
	}
	if c.sent != nil {
		c.sent(cmd)
	}
	msg, ok := c.answers[cmd]
	if !ok {
		verb, name, _ := strings.Cut(cmd, " ")
		msg = map[string]string{"op": "Made " + name + " a server operator", "deop": "Made " + name + " no longer a server operator"}[verb]
	}
	if line := "[12:00:00] [Server thread/INFO]: " + msg; match(line) {
		return line, true, nil
	}
	<-ctx.Done()
	return "", true, ctx.Err()
}

// resolver maps lower-case names to UUIDs. No account has a name it
// lacks, and the lookup of a name mapped to "" fails.
type resolver map[string]string

func (r resolver) Resolve(_ context.Context, name string) (string, error) {
	u, ok := r[strings.ToLower(name)]
	switch {
	case !ok:
		return "", ErrNoAccount
	case u == "":
		return "", errors.New("profile lookup: HTTP 429")
	}
	return u, nil
}

func readList[T any](t *testing.T, path string) []T {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var list []T
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatalf("%s: %v", filepath.Base(path), err)
	}
	return list
}

func readOps(t *testing.T, dir string) []operator {
	return readList[operator](t, filepath.Join(dir, opsFile))
}

func readPlayers(t *testing.T, dir string) []player {
	return readList[player](t, filepath.Join(dir, whitelistFile))
}

func names[T any](list []T, f func(T) string) string {
	var out []string
	for _, x := range list {
		out = append(out, f(x))
	}
	return strings.Join(out, ",")
}

func TestPrepareMergesAndRemovesOnlyManaged(t *testing.T) {
	dir := t.TempDir()
	// Entries added in game before the runtime managed anything.
	for name, list := range map[string]string{
		opsFile:       `[{"uuid":"` + uDinn + `","name":"Dinnerbone","level":2,"bypassesPlayerLimit":true}]`,
		whitelistFile: `[{"uuid":"` + uDinn + `","name":"Dinnerbone"}]`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(list), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := &Manager{Dir: openDir(t, dir), Resolver: resolver{"jeb_": uJeb}}
	a := &runtimev1.Access{
		Operators: []runtimev1.Operator{{UUID: uNotch, Name: "Notch", Level: 3, BypassesPlayerLimit: true}},
		Allowlist: &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{{Name: "jeb_"}, {Name: "Notch", UUID: uNotch}, {Name: "nobody"}}},
	}
	if _, err := m.Prepare(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	ops := readOps(t, dir)
	if got := names(ops, func(o operator) string { return o.Name }); got != "Dinnerbone,Notch" {
		t.Errorf("ops = %s", got)
	}
	if ops[1].Level != 3 || !ops[1].BypassesPlayerLimit {
		t.Errorf("notch = %+v", ops[1])
	}
	if got := names(readPlayers(t, dir), func(p player) string { return p.Name + "=" + p.UUID[:4] }); got != "Dinnerbone=6169,jeb_=853c,Notch=069a" {
		t.Errorf("whitelist = %s (unresolvable names are skipped)", got)
	}

	// Removing entries removes only what the runtime added.
	m2 := &Manager{Dir: openDir(t, dir), Resolver: resolver{}} // new process: state from disk
	if _, err := m2.Prepare(t.Context(), &runtimev1.Access{}); err != nil {
		t.Fatal(err)
	}
	if got := names(readOps(t, dir), func(o operator) string { return o.Name }); got != "Dinnerbone" {
		t.Errorf("ops after removal = %s", got)
	}
	if got := names(readPlayers(t, dir), func(p player) string { return p.Name }); got != "Dinnerbone" {
		t.Errorf("whitelist after removal = %s", got)
	}
}

func TestPrepareKeepsUnreadableListAside(t *testing.T) {
	dir := t.TempDir()
	broken := `[{"uuid":"` + uDinn + `","name":"Dinnerbone","level":4},]` // a hand edit with a trailing comma
	if err := os.WriteFile(filepath.Join(dir, opsFile), []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &runtimev1.Access{Operators: []runtimev1.Operator{{UUID: uNotch, Name: "Notch", Level: 4}}}
	if _, err := (&Manager{Dir: openDir(t, dir)}).Prepare(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if got := names(readOps(t, dir), func(o operator) string { return o.Name }); got != "Notch" {
		t.Errorf("ops = %s", got)
	}
	if b, err := os.ReadFile(filepath.Join(dir, opsFile+".bak")); err != nil || string(b) != broken {
		t.Errorf("ops.json.bak = %q, %v", b, err)
	}
}

func TestResolvedNamesAreKept(t *testing.T) {
	dir := t.TempDir()
	a := &runtimev1.Access{Allowlist: &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{{Name: "Jeb_"}}}}
	if _, err := (&Manager{Dir: openDir(t, dir), Resolver: resolver{"jeb_": uJeb}}).Prepare(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	// The name now belongs to someone else: the stored UUID wins.
	if _, err := (&Manager{Dir: openDir(t, dir), Resolver: resolver{"jeb_": uDinn}}).Prepare(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if ps := readPlayers(t, dir); len(ps) != 1 || ps[0].UUID != uJeb {
		t.Errorf("whitelist = %+v", ps)
	}
}

// accounts owns the names the live tests use.
var accounts = resolver{"notch": uNotch, "jeb_": uJeb, "dinnerbone": uDinn}

func TestApplyLive(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{Dir: openDir(t, dir), Resolver: accounts}
	ctx := t.Context()
	start := &runtimev1.Access{Operators: []runtimev1.Operator{
		{UUID: uNotch, Name: "Notch", Level: 4},
		{UUID: uDinn, Name: "Dinnerbone", Level: 4},
	}}
	if _, err := m.Prepare(ctx, start); err != nil {
		t.Fatal(err)
	}

	c := &gameConsole{t: t, dir: dir, opLevel: 4} // ops.json is compared
	next := &runtimev1.Access{
		Operators: []runtimev1.Operator{
			{UUID: uNotch, Name: "Notch", Level: 2},                               // lowered: deop now, exact level at next start
			{UUID: uJeb, Name: "jeb_", Level: 4},                                  // added at op-permission-level: op
			{UUID: "11111111-1111-1111-1111-111111111111", Name: "Low", Level: 1}, // below opLevel: waits for restart
		},
		Allowlist: &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{{Name: "jeb_", UUID: uJeb}}},
	}
	if err := m.ApplyLive(ctx, next, c, 4); err != nil {
		t.Fatal(err)
	}
	want := "whitelist reload|whitelist on|deop Notch|op jeb_|deop Dinnerbone"
	if got := strings.Join(c.cmds, "|"); got != want {
		t.Errorf("commands = %s\nwant       %s", got, want)
	}
	if got := names(readPlayers(t, dir), func(p player) string { return p.Name }); got != "jeb_" {
		t.Errorf("whitelist = %s", got)
	}

	// No change: no commands.
	c.cmds = nil
	if err := m.ApplyLive(ctx, next, c, 4); err != nil {
		t.Fatal(err)
	}
	if len(c.cmds) != 0 {
		t.Errorf("unchanged access sent %v", c.cmds)
	}

	// Allowlist off and emptied.
	if err := m.ApplyLive(ctx, &runtimev1.Access{Operators: next.Operators}, c, 4); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.cmds, "|"); got != "whitelist reload|whitelist off" {
		t.Errorf("commands = %s", got)
	}
}

func TestApplyLiveRetriesFailedCommands(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{Dir: openDir(t, dir), Resolver: accounts}
	ctx := t.Context()
	ops := []runtimev1.Operator{{UUID: uNotch, Name: "Notch", Level: 4}, {UUID: uJeb, Name: "jeb_", Level: 4}}
	if _, err := m.Prepare(ctx, &runtimev1.Access{Operators: ops}); err != nil {
		t.Fatal(err)
	}
	// Both are removed; the console does not take Notch's deop.
	if err := m.ApplyLive(ctx, &runtimev1.Access{}, &fakeConsole{fail: "deop Notch"}, 4); err == nil {
		t.Fatal("failed deop not reported")
	}
	c := &fakeConsole{}
	if err := m.ApplyLive(ctx, &runtimev1.Access{}, c, 4); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.cmds, "|"); got != "deop Notch" {
		t.Errorf("retry sent %q, want only the failed deop", got)
	}
}

// whitelist.json is written before "whitelist reload", so a player
// removed before a failed reload is retried must still leave the file.
func TestApplyLiveRetriesWhitelistReload(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{Dir: openDir(t, dir)}
	ctx := t.Context()
	empty := &runtimev1.Access{Allowlist: &runtimev1.Allowlist{Enabled: true}}
	notch := &runtimev1.Access{Allowlist: &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{{Name: "Notch", UUID: uNotch}}}}
	if _, err := m.Prepare(ctx, empty); err != nil {
		t.Fatal(err)
	}
	failing := &fakeConsole{fail: "whitelist reload"}
	if err := m.ApplyLive(ctx, notch, failing, 4); err == nil {
		t.Fatal("failed reload not reported")
	}
	c := &fakeConsole{}
	if err := m.ApplyLive(ctx, empty, c, 4); err != nil {
		t.Fatal(err)
	}
	if got := names(readPlayers(t, dir), func(p player) string { return p.Name }); got != "" || strings.Join(c.cmds, "|") != "whitelist reload" {
		t.Errorf("whitelist = %q after %q", got, c.cmds)
	}

	// Without a change, only the reload is retried.
	if err := m.ApplyLive(ctx, notch, failing, 4); err == nil {
		t.Fatal("failed reload not reported")
	}
	c = &fakeConsole{}
	if err := m.ApplyLive(ctx, notch, c, 4); err != nil || strings.Join(c.cmds, "|") != "whitelist reload" {
		t.Errorf("retry sent %q, %v", c.cmds, err)
	}

	// A failed lookup says nothing about the name, so the change is
	// retried, keeping what resolved.
	m.Resolver = resolver{"jeb_": ""}
	both := &runtimev1.Access{Allowlist: &runtimev1.Allowlist{Enabled: true, Players: []runtimev1.Player{{Name: "Notch", UUID: uNotch}, {Name: "jeb_"}}}}
	if err := m.ApplyLive(ctx, both, &fakeConsole{}, 4); err == nil || !strings.Contains(err.Error(), "jeb_") {
		t.Errorf("failed lookup: %v", err)
	}
	m.Resolver = accounts
	if err := m.ApplyLive(ctx, both, &fakeConsole{}, 4); err != nil {
		t.Fatal(err)
	}
	if got := names(readPlayers(t, dir), func(p player) string { return p.Name }); got != "Notch,jeb_" {
		t.Errorf("whitelist = %q", got)
	}
}

// op and deop take a name, and names move between accounts: a live change
// needs the name confirmed for the listed UUID, and the server's answer.
func TestApplyLiveConfirmsTheAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		ctx := t.Context()
		// jeb_ is another account's name now and no account is named
		// Dinnerbone: those wait for the next start. Notch's lookup fails,
		// which says nothing about the name, so that one is retried. Mojang
		// has no Bedrock (Floodgate) names: .Steve waits for the next start
		// without a lookup, which would fail.
		m := &Manager{Dir: openDir(t, dir), Resolver: resolver{"jeb_": uDinn, "notch": "", ".steve": ""}}
		start := &runtimev1.Access{Operators: []runtimev1.Operator{{UUID: uNotch, Name: "Notch", Level: 4}, {UUID: uDinn, Name: "Dinnerbone", Level: 4}}}
		if _, err := m.Prepare(ctx, start); err != nil {
			t.Fatal(err)
		}
		next := &runtimev1.Access{Operators: []runtimev1.Operator{
			{UUID: uJeb, Name: "jeb_", Level: 4}, {UUID: "00000000-0000-0000-0009-01f64f65c7c3", Name: ".Steve", Level: 4}}}
		c := &fakeConsole{}
		if err := m.ApplyLive(ctx, next, c, 4); err == nil || !strings.Contains(err.Error(), "Notch") || len(c.cmds) != 0 {
			t.Fatalf("sent %q, %v; want nothing, and Notch's failed lookup reported", c.cmds, err)
		}

		// Nothing was recorded, so all run once confirmed. Only chat
		// answers the op.
		m.Resolver = resolver{"notch": uNotch, "jeb_": uJeb, "dinnerbone": uDinn, ".steve": ""}
		c = &fakeConsole{answers: map[string]string{
			"op jeb_":    "<Steve> Made jeb_ a server operator",
			"deop Notch": "Nothing changed. The player is not an operator",
		}}
		if err := m.ApplyLive(ctx, next, c, 4); err == nil || strings.Join(c.cmds, "|") != "op jeb_|deop Notch|deop Dinnerbone" {
			t.Fatalf("sent %q, %v", c.cmds, err)
		}
		c = &fakeConsole{}
		if err := m.ApplyLive(ctx, next, c, 4); err != nil || strings.Join(c.cmds, "|") != "op jeb_" {
			t.Errorf("retry sent %q, %v; want only the unanswered op", c.cmds, err)
		}
	})
}

// Before 1.13 the game answers op and deop with other words, in which Forge
// and Paper keep formatting codes.
func TestApplyLiveBefore113(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &Manager{Dir: openDir(t, t.TempDir()), Resolver: accounts}
		start := &runtimev1.Access{Operators: []runtimev1.Operator{{UUID: uNotch, Name: "Notch", Level: 4}, {UUID: uDinn, Name: "Dinnerbone", Level: 4}}}
		if _, err := m.Prepare(t.Context(), start); err != nil {
			t.Fatal(err)
		}
		c := &fakeConsole{answers: map[string]string{
			"op jeb_":         "Opped §rjeb_§r",
			"deop Notch":      "De-opped §fNotch",
			"deop Dinnerbone": "§cCould not de-op §r§cDinnerbone§r",
		}}
		next := &runtimev1.Access{Operators: []runtimev1.Operator{{UUID: uJeb, Name: "jeb_", Level: 4}}}
		if err := m.ApplyLive(t.Context(), next, c, 4); err != nil || len(c.cmds) != 3 {
			t.Errorf("sent %q, %v; want every answer accepted", c.cmds, err)
		}
	})
}

// The server may have applied an op whose answer was missed, so its UUID
// stays the runtime's: unlisting it deops it, live and at the next start.
func TestApplyLiveRevokesUnansweredOps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		ctx := t.Context()
		jeb := func(level int32) *runtimev1.Access {
			return &runtimev1.Access{Operators: []runtimev1.Operator{{UUID: uJeb, Name: "jeb_", Level: level}}}
		}
		missed := func(cmd string) *fakeConsole { return &fakeConsole{answers: map[string]string{cmd: "(lost)"}} }
		start := func() *Manager {
			m := &Manager{Dir: openDir(t, dir), Resolver: accounts}
			if _, err := m.Prepare(ctx, &runtimev1.Access{}); err != nil {
				t.Fatal(err)
			}
			if err := m.ApplyLive(ctx, jeb(4), missed("op jeb_"), 4); err == nil {
				t.Fatal("missed answer not reported")
			}
			return m
		}

		m := start()
		saved := `[{"uuid":"` + uJeb + `","name":"jeb_","level":4,"bypassesPlayerLimit":false}]` // by the server
		if err := os.WriteFile(filepath.Join(dir, opsFile), []byte(saved), 0o644); err != nil {
			t.Fatal(err)
		}
		// Unlisted: deopped, and as that answer is missed too, dropped from
		// ops.json at the next start.
		c := missed("deop jeb_")
		if err := m.ApplyLive(ctx, &runtimev1.Access{}, c, 4); err == nil || strings.Join(c.cmds, "|") != "deop jeb_" {
			t.Errorf("unlisted: sent %q, %v", c.cmds, err)
		}
		m = start()
		if ops := readOps(t, dir); len(ops) != 0 {
			t.Errorf("ops.json = %+v", ops)
		}

		// Listed below op-permission-level, which it may have: deopped.
		c = &fakeConsole{}
		if err := m.ApplyLive(ctx, jeb(2), c, 4); err != nil || strings.Join(c.cmds, "|") != "deop jeb_" {
			t.Errorf("lowered: sent %q, %v", c.cmds, err)
		}

		// The agent dies once the server applied the second op of a batch:
		// the next start, with both unlisted, still drops both.
		fresh, crashed := t.TempDir(), t.TempDir()
		m = &Manager{Dir: openDir(t, fresh), Resolver: accounts}
		if _, err := m.Prepare(ctx, &runtimev1.Access{}); err != nil {
			t.Fatal(err)
		}
		var opped []operator
		c = &fakeConsole{sent: func(cmd string) {
			name := strings.TrimPrefix(cmd, "op ")
			opped = append(opped, operator{UUID: accounts[strings.ToLower(name)], Name: name, Level: 4})
			if err := writeJSONList(m.Dir, opsFile, opped); err != nil {
				t.Fatal(err)
			}
			if len(opped) == 2 {
				if err := os.CopyFS(crashed, os.DirFS(fresh)); err != nil {
					t.Fatal(err)
				}
			}
		}}
		both := jeb(4)
		both.Operators = append(both.Operators, runtimev1.Operator{UUID: uNotch, Name: "Notch", Level: 4})
		if err := m.ApplyLive(ctx, both, c, 4); err != nil || len(opped) != 2 {
			t.Fatalf("sent %q, %v", c.cmds, err)
		}
		if _, err := (&Manager{Dir: openDir(t, crashed)}).Prepare(ctx, &runtimev1.Access{}); err != nil {
			t.Fatal(err)
		}
		if ops := readOps(t, crashed); len(ops) != 0 {
			t.Errorf("after a crash: ops.json = %+v", ops)
		}
	})
}

// After a deop the server may have applied, or a confirmed deop whose op
// never went out, the account is not at its recorded level: going back to
// that level ops it again.
func TestApplyLiveAfterADeop(t *testing.T) {
	jeb := func(level int32) *runtimev1.Access {
		return &runtimev1.Access{Operators: []runtimev1.Operator{{UUID: uJeb, Name: "jeb_", Level: level}}}
	}
	for _, c := range []struct {
		name           string
		from, to, live int32 // live: op-permission-level
		console        *fakeConsole
	}{
		{"deop answer missed", 4, 2, 4, &fakeConsole{answers: map[string]string{"deop jeb_": "(lost)"}}},
		{"op not sent after the deop", 3, 4, 3, &fakeConsole{fail: "op jeb_"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				m := &Manager{Dir: openDir(t, t.TempDir()), Resolver: accounts}
				if _, err := m.Prepare(ctx, jeb(c.from)); err != nil {
					t.Fatal(err)
				}
				if err := m.ApplyLive(ctx, jeb(c.to), c.console, c.live); err == nil {
					t.Fatalf("sent %q without an error", c.console.cmds)
				}
				back := &fakeConsole{}
				if err := m.ApplyLive(ctx, jeb(c.from), back, c.live); err != nil || strings.Join(back.cmds, "|") != "op jeb_" {
					t.Errorf("back to level %d: sent %q, %v", c.from, back.cmds, err)
				}
			})
		})
	}
}

func TestMojangResolver(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a/broken":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/b/broken":
			_, _ = w.Write([]byte(`{"id":"853c80ef3c3749fdaa49938b674adae6","name":"broken"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	r := &MojangResolver{Client: srv.Client(), BaseURLs: []string{"https://a.example/a/", "https://b.example/b/"}}
	if u, err := r.Resolve(t.Context(), "broken"); err != nil || u != uJeb {
		t.Errorf("fallback: %s %v", u, err)
	}
	if _, err := r.Resolve(t.Context(), "nobody"); !errors.Is(err, ErrNoAccount) {
		t.Errorf("unknown name: %v", err)
	}
}

func openDir(t *testing.T, path string) *datadir.Dir {
	t.Helper()
	d, err := datadir.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// A start that dies between the lists and its record must not leave entries
// that later pass for ones added in game.
func TestInterruptedPrepareOwnsItsEntries(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{Dir: openDir(t, dir)}
	if _, err := m.Prepare(t.Context(), &runtimev1.Access{Generation: 1}); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(dir, datadir.StateDir, stateFile)
	saved := must(os.ReadFile(record))
	if err := errors.Join(os.Remove(record), os.MkdirAll(filepath.Join(record, "in the way"), 0o755)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Prepare(t.Context(), spec(2)); err == nil {
		t.Fatal("prepared without a record")
	}
	if err := errors.Join(os.RemoveAll(record), os.WriteFile(record, saved, 0o644)); err != nil {
		t.Fatal(err)
	}
	m = &Manager{Dir: openDir(t, dir)}
	if _, err := m.Prepare(t.Context(), &runtimev1.Access{Generation: 3}); err != nil {
		t.Fatal(err)
	}
	if ops, players := opNames(t, dir), playerNames(t, dir); ops != "" || players != "" {
		t.Errorf("operators %q and players %q stay after they were unlisted", ops, players)
	}
}
