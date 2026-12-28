package agent

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/access"
	"github.com/qumine/server/archive"
	"github.com/qumine/server/backup"
	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/fetch"
)

const (
	uuidNotch = "069a79f4-44e9-4726-a5be-fca90e38aaf5"
	uuidJeb   = "853c80ef-3c37-49fd-aa49-938b674adae6"
	uuidDinn  = "61699b2e-d327-4a01-9f1e-0ea8c3f06bc6"
)

// movedServer is one server's data directory and its agent token.
type movedServer struct {
	t        *testing.T
	software runtimev1.SoftwareType
	dir      string
	token    string
	host     string   // unless it differs with the token
	players  accounts // by name
}

func (s movedServer) start(a *runtimev1.Access) {
	s.t.Helper()
	if err := s.prepare(a); err != nil {
		s.t.Fatal(err)
	}
}

func (s movedServer) prepare(a *runtimev1.Access, addons ...runtimev1.Addon) error {
	s.t.Helper()
	d, err := datadir.Open(s.dir)
	if err != nil {
		s.t.Fatal(err)
	}
	defer d.Close()
	token := filepath.Join(s.t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(s.token), 0o600); err != nil {
		s.t.Fatal(err)
	}
	game := s.t.TempDir() // Bedrock's installation
	for _, name := range []string{"allowlist.json", "permissions.json", "config/default/permissions.json"} {
		writeData(s.t, game, name, "[]")
	}
	opts := Options{Paths: config.Paths{AgentToken: token}, Log: slog.New(slog.DiscardHandler), gameDir: game,
		observe: func(dist.Progress) {}, hostname: cmp.Or(s.host, "host-"+s.token)}
	if s.players != nil {
		opts.Resolver = s.players
	}
	opts.defaults()
	cfg := &runtimev1.Config{Server: runtimev1.ServerConfig{Software: runtimev1.Software{Type: s.software, Version: "26.3"}, Game: runtimev1.Game{MaxPlayers: 20}, Addons: addons}}
	_, err = prepare(s.t.Context(), opts, cfg, a, &config.RuntimeInfo{Type: s.software, Version: "26.3"}, d)
	return err
}

// restored is a server with the token whose volume was filled from a backup
// of s. An older runtime's backup doesn't say which server it is from.
func (s movedServer) restored(token string, older bool) movedServer {
	s.t.Helper()
	level := "world/level.dat"
	if s.software == runtimev1.SoftwareBedrock {
		level = "worlds/world/level.dat"
	}
	writeData(s.t, s.dir, level, string(levelDat(s.t)))
	var buf bytes.Buffer
	if err := archive.Create(s.t.Context(), s.dir, &buf); err != nil {
		s.t.Fatal(err)
	}
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(buf.Bytes()) }))
	defer host.Close()
	to := s
	to.dir, to.token = s.t.TempDir(), token
	_, err := backup.Restore(s.t.Context(), openDir(s.t, to.dir), agentv1.RestoreRequest{
		URL: host.URL + "/backup", Checksum: fmt.Sprintf("sha256:%x", sha256.Sum256(buf.Bytes())), MaxBytes: 1 << 30,
	}, &fetch.Downloader{Client: host.Client()}, slog.New(slog.DiscardHandler))
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(to.dir, datadir.Host)); err == nil {
		s.t.Error("the restored volume names a host")
	}
	if older {
		to.olderRuntime()
	}
	return to
}

// olderRuntime leaves the state as a start of v0.9.0 does.
func (s movedServer) olderRuntime() {
	s.t.Helper()
	name := ".qumine/access.json"
	if s.software == runtimev1.SoftwareBedrock {
		name = ".qumine/bedrock-access.json"
	}
	s.editState(name, func(st map[string]any) { delete(st, "server") })
}

func (s movedServer) editState(name string, edit func(map[string]any)) {
	s.t.Helper()
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		s.t.Fatal(err)
	}
	var st map[string]any
	if err := json.Unmarshal(b, &st); err != nil {
		s.t.Fatal(err)
	}
	edit(st)
	b, _ = json.Marshal(st)
	writeData(s.t, s.dir, name, string(b))
}

func writeData(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// switchList is /whitelist on or off, which the game keeps in its settings.
func (s movedServer) switchList(on bool) {
	s.t.Helper()
	name, from, to := "server.properties", "white-list=true", "white-list=false"
	if s.software == runtimev1.SoftwarePumpkin {
		name, from, to = "pumpkin.toml", "white_list = true", "white_list = false"
	}
	if on {
		from, to = to, from
	}
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil || !strings.Contains(string(b), from) {
		s.t.Fatalf("no %q in %s: %v\n%s", from, name, err, b)
	}
	writeData(s.t, s.dir, name, strings.Replace(string(b), from, to, 1))
}

func (s movedServer) list(name string) string {
	s.t.Helper()
	if s.software == runtimev1.SoftwarePumpkin {
		name = "data/" + name
	}
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		s.t.Fatal(err)
	}
	var entries []struct{ Name, XUID string }
	if err := json.Unmarshal(b, &entries); err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, strings.TrimSuffix(e.Name+"/"+e.XUID, "/"))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// lists describes who gets in: the switch, the operators and the players.
func (s movedServer) lists() string {
	s.t.Helper()
	name, on := "server.properties", "white-list=true"
	switch s.software {
	case runtimev1.SoftwarePumpkin:
		name, on = "pumpkin.toml", "white_list = true"
	case runtimev1.SoftwareBedrock:
		b, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			s.t.Fatal(err)
		}
		state := "open"
		if strings.Contains(string(b), "allow-list=true") {
			state = "listed"
		}
		return state + ", operators: " + s.list("permissions.json") + ", players: " + s.list("allowlist.json")
	}
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		s.t.Fatal(err)
	}
	state := "open"
	if strings.Contains(string(b), on) {
		state = "listed"
	}
	return state + ", operators: " + s.list("ops.json") + ", players: " + s.list("whitelist.json")
}

// differences are what the platform takes for changes made in game.
func (s movedServer) differences() string {
	s.t.Helper()
	r := (&access.Manager{Dir: openDir(s.t, s.dir), Pumpkin: s.software == runtimev1.SoftwarePumpkin}).Report()
	if r == nil || r.Generation != 1 || r.Error != "" || r.Invalid+r.MoreAdded != 0 {
		s.t.Fatalf("report %+v", r)
	}
	var out []string
	if r.AllowlistEnabled != nil {
		out = append(out, fmt.Sprint("list=", *r.AllowlistEnabled))
	}
	for _, o := range r.OperatorsAdded {
		out = append(out, "+op "+o.Name)
	}
	for _, o := range r.OperatorsRemoved {
		out = append(out, "-op "+o.Name)
	}
	for _, p := range r.PlayersAdded {
		out = append(out, "+"+p.Name)
	}
	for _, p := range r.PlayersRemoved {
		out = append(out, "-"+p.Name)
	}
	return strings.Join(out, ", ")
}

// Backups hold the agent's record of the access lists it applied, by their
// generation on one server. Generations of two servers are often the same.
func TestAccessOfAMovedWorld(t *testing.T) {
	open := &runtimev1.Access{Generation: 1}
	listed := &runtimev1.Access{Generation: 1, Allowlist: &runtimev1.Allowlist{Enabled: true, Enforce: true}}
	people := func(op, player string) *runtimev1.Access {
		ids := map[string]string{"Notch": uuidNotch, "jeb_": uuidJeb, "Dinnerbone": uuidDinn}
		return &runtimev1.Access{Generation: 1, Operators: []runtimev1.Operator{{UUID: ids[op], Name: op, Level: 4}},
			Allowlist: &runtimev1.Allowlist{Enabled: true, Enforce: true, Players: []runtimev1.Player{{UUID: ids[player], Name: player}}}}
	}
	turnOff := func(s movedServer) { s.switchList(false) }
	turnOn := func(s movedServer) { s.switchList(true) }
	removeAll := func(s movedServer) { // in game
		writeData(s.t, s.dir, "ops.json", "[]")
		writeData(s.t, s.dir, "whitelist.json", "[]")
	}
	const none = "operators: , players: "
	for _, tt := range []struct {
		name   string
		from   *runtimev1.Access
		inGame func(movedServer)
		own    bool // restored into the same server
		to     *runtimev1.Access
		want   string
		diff   string // reported as changed in game
		// older and olderDiff are what a backup by an older runtime gives,
		// if older is set.
		older, olderDiff string
		pumpkin          bool // too, where the switch is in another file
	}{
		{pumpkin: true, name: "open to listed", from: open, to: listed, want: "listed, " + none},
		{pumpkin: true, name: "listed to open", from: listed, to: open, want: "open, " + none},
		{pumpkin: true, name: "turned off in game", from: listed, inGame: turnOff, to: listed, want: "listed, " + none},
		// Without the server's name, it could be this one's own choice.
		{name: "turned on in game", from: open, inGame: turnOn, to: open, want: "open, " + none, older: "listed, " + none, olderDiff: "list=true"},
		{pumpkin: true, name: "other people", from: people("Notch", "jeb_"), to: people("jeb_", "Dinnerbone"), want: "listed, operators: jeb_, players: Dinnerbone"},
		{name: "other people to nobody", from: people("Notch", "jeb_"), to: open, want: "open, " + none},
		{name: "own backup", from: people("Notch", "jeb_"), inGame: removeAll, own: true, to: people("Notch", "jeb_"), want: "listed, " + none, diff: "-op Notch, -jeb_"},
		{name: "own backup turned on in game", from: open, inGame: turnOn, own: true, to: open, want: "listed, " + none, diff: "list=true"},
		// It may be on again since the backup.
		{name: "own backup turned off in game", from: listed, inGame: turnOff, own: true, to: listed, want: "listed, " + none},
	} {
		for _, software := range []runtimev1.SoftwareType{runtimev1.SoftwarePaper, runtimev1.SoftwarePumpkin} {
			if software == runtimev1.SoftwarePumpkin && !tt.pumpkin {
				continue
			}
			for _, older := range []bool{false, true} {
				name := tt.name + "/" + string(software)
				if older {
					name += "/older"
				}
				t.Run(name, func(t *testing.T) {
					a := movedServer{t: t, software: software, dir: t.TempDir(), token: "a"}
					a.start(tt.from)
					if tt.inGame != nil {
						tt.inGame(a)
					}
					token, want, diff := "b", tt.want, tt.diff
					if tt.own {
						token = "a"
					}
					if older && tt.older != "" {
						want, diff = tt.older, tt.olderDiff
					}
					b := a.restored(token, older)
					for _, start := range []string{"first", "second"} {
						b.start(tt.to)
						if got := b.lists(); got != want {
							t.Errorf("%s start: %s, want %s", start, got, want)
						}
					}
					if got := b.differences(); got != diff {
						t.Errorf("differences %q, want %q", got, diff)
					}
				})
			}
		}
	}
}

// On its own volume, a server keeps what was changed in game, but only over a
// record of the lists it is given.
func TestAccessOfTheSameServer(t *testing.T) {
	list := func(p ...runtimev1.Player) *runtimev1.Access {
		return &runtimev1.Access{Generation: 1, Allowlist: &runtimev1.Allowlist{Enabled: true, Enforce: true, Players: p}}
	}
	listed, named := list(), list(runtimev1.Player{Name: "jeb_"})
	server := func(t *testing.T, a *runtimev1.Access) movedServer {
		s := movedServer{t: t, software: runtimev1.SoftwarePaper, dir: t.TempDir(), token: "a", host: "survival-0", players: accounts{"jeb_": uuidJeb}}
		s.start(a)
		return s
	}
	check := func(t *testing.T, s movedServer, a *runtimev1.Access, want, diff string) {
		t.Helper()
		s.start(a)
		if got := s.lists(); got != want {
			t.Errorf("%s, want %s", got, want)
		}
		if got := s.differences(); got != diff {
			t.Errorf("differences %q, want %q", got, diff)
		}
	}
	account := func(t *testing.T, s movedServer, want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(s.dir, "whitelist.json"))
		if err != nil || strings.Count(string(b), "uuid") != 1 || !strings.Contains(string(b), want) {
			t.Errorf("allowlist %s, %v, want only %s", b, err, want)
		}
	}
	const open, nobody = "open, operators: , players: ", "listed, operators: , players: "

	t.Run("turned off in game", func(t *testing.T) {
		s := server(t, listed)
		s.switchList(false)
		check(t, s, listed, open, "list=false")
		// Back from an older runtime, it could be another server's world.
		s.olderRuntime()
		check(t, s, listed, nobody, "")
	})
	t.Run("record of other lists", func(t *testing.T) {
		s := server(t, listed)
		s.switchList(false)
		s.editState(".qumine/access.json", func(st map[string]any) { st["asserted"] = map[string]any{"allowlistEnabled": false} })
		check(t, s, listed, nobody, "")
	})
	t.Run("new token", func(t *testing.T) {
		s := server(t, named)
		s.token, s.players = "b", accounts{"jeb_": uuidNotch} // the name changed hands
		check(t, s, named, "listed, operators: , players: jeb_", "")
		account(t, s, uuidJeb)
	})
	t.Run("another server looks names up itself", func(t *testing.T) {
		s := server(t, named)
		// Of the same name, in another namespace.
		b := s.restored("b", false)
		b.players = accounts{"jeb_": uuidNotch}
		check(t, b, named, "listed, operators: , players: jeb_", "")
		account(t, b, uuidNotch)
		// From a snapshot, which has every file.
		s.token, s.host, s.players = "c", "other-0", b.players
		check(t, s, named, "listed, operators: , players: jeb_", "")
		account(t, s, uuidNotch)
	})
	t.Run("interrupted start", func(t *testing.T) {
		s := server(t, &runtimev1.Access{Generation: 1}).restored("b", false)
		if err := s.prepare(listed, runtimev1.Addon{Name: "broken"}); err == nil {
			t.Fatal("started with a broken addon")
		}
		check(t, s, listed, nobody, "")
	})
	t.Run("malformed state", func(t *testing.T) {
		s := server(t, listed)
		s.switchList(false)
		writeData(t, s.dir, ".qumine/access.json", "{")
		if err := s.prepare(listed); err == nil {
			t.Error("started: " + s.lists())
		}
	})
}

func TestBedrockAccessOfAMovedWorld(t *testing.T) {
	lists := func(op, name, xuid string) *runtimev1.Access {
		return &runtimev1.Access{Generation: 1, Bedrock: &runtimev1.BedrockAccess{
			Operators: []runtimev1.BedrockPlayer{{XUID: op, Name: "Op" + op}},
			Allowlist: &runtimev1.BedrockAllowlist{Enabled: true, Players: []runtimev1.BedrockPlayer{{Name: name, XUID: xuid}}}}}
	}
	check := func(t *testing.T, s movedServer, a *runtimev1.Access, want string) {
		t.Helper()
		s.start(a)
		if got := s.lists(); got != want {
			t.Errorf("%s, want %s", got, want)
		}
		if r := (&access.BedrockManager{Dir: openDir(t, s.dir)}).Report(); r.Generation != 1 || r.Error != "" || r.More != 0 {
			t.Errorf("report %+v", r)
		}
	}
	for _, older := range []bool{false, true} {
		t.Run(fmt.Sprint("older=", older), func(t *testing.T) {
			a := movedServer{t: t, software: runtimev1.SoftwareBedrock, dir: t.TempDir(), token: "a"}
			a.start(lists("1", "Ann", "2"))
			b := a.restored("b", older)
			check(t, b, lists("3", "Bob", ""), "listed, operators: /3, players: Bob Op3/3")
			// The settings name Bob's account, which the record doesn't.
			c := b.restored("c", older)
			check(t, c, lists("3", "Bob", "5"), "listed, operators: /3, players: Bob/5 Op3/3")
			// This server's own in-game changes stand, also in its backup.
			writeData(t, c.dir, "allowlist.json", "[]")
			check(t, c.restored("c", older), lists("3", "Bob", "5"), "listed, operators: /3, players: ")
		})
	}

	// The server found Bob's account, and then got a new token.
	s := movedServer{t: t, software: runtimev1.SoftwareBedrock, dir: t.TempDir(), token: "a", host: "survival-0"}
	s.start(lists("3", "Bob", ""))
	writeData(t, s.dir, "allowlist.json", `[{"name":"Bobby","xuid":"5"},{"name":"Op3","xuid":"3"}]`)
	s.editState(".qumine/bedrock-access.json", func(st map[string]any) {
		for _, p := range st["allowlist"].([]any) {
			if p := p.(map[string]any); p["name"] == "Bob" {
				p["xuid"] = "5"
			}
		}
	})
	another := s.restored("c", false) // of the same name
	s.token = "b"
	check(t, s, lists("3", "Bob", ""), "listed, operators: /3, players: Bobby/5 Op3/3")
	check(t, another, lists("3", "Bob", ""), "listed, operators: /3, players: Bob Op3/3")
}
