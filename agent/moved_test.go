package agent

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/access"
	"github.com/qumine/server/archive"
	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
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
}

func (s movedServer) start(a *runtimev1.Access) {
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
		observe: func(dist.Progress) {}}
	opts.defaults()
	cfg := &runtimev1.Config{Server: runtimev1.ServerConfig{Software: runtimev1.Software{Type: s.software, Version: "26.3"}, Game: runtimev1.Game{MaxPlayers: 20}}}
	if _, err := prepare(s.t.Context(), opts, cfg, a, &config.RuntimeInfo{Type: s.software, Version: "26.3"}, d); err != nil {
		s.t.Fatal(err)
	}
}

// restored is a server with the token whose volume was filled from a backup
// of s. An older runtime's backup doesn't say which server it is from.
func (s movedServer) restored(token string, older bool) movedServer {
	s.t.Helper()
	f, err := os.Create(filepath.Join(s.t.TempDir(), "backup.tar.zst"))
	if err != nil {
		s.t.Fatal(err)
	}
	defer f.Close()
	if err := archive.Create(s.t.Context(), s.dir, f); err != nil {
		s.t.Fatal(err)
	}
	to := s
	to.dir, to.token = s.t.TempDir(), token
	if _, err := archive.Extract(s.t.Context(), f, to.dir, archive.Options{MaxBytes: 1 << 30}); err != nil {
		s.t.Fatal(err)
	}
	for _, name := range []string{".qumine/access.json", ".qumine/bedrock-access.json"} {
		var st map[string]any
		b, err := os.ReadFile(filepath.Join(to.dir, name))
		if !older || err != nil {
			continue
		}
		if err := json.Unmarshal(b, &st); err != nil {
			s.t.Fatal(err)
		}
		delete(st, "server")
		b, _ = json.Marshal(st)
		writeData(s.t, to.dir, name, string(b))
	}
	return to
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

func (s movedServer) report() *agentv1.AccessReport {
	d := openDir(s.t, s.dir)
	return (&access.Manager{Dir: d, Pumpkin: s.software == runtimev1.SoftwarePumpkin}).Report()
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
		// older is what a backup by an older runtime gives, if not want.
		older   string
		pumpkin bool // too, where the switch is in another file
	}{
		{pumpkin: true, name: "open to listed", from: open, to: listed, want: "listed, " + none},
		{pumpkin: true, name: "listed to open", from: listed, to: open, want: "open, " + none},
		{pumpkin: true, name: "turned off in game", from: listed, inGame: turnOff, to: listed, want: "listed, " + none},
		// Without the server's name, it could be this one's own choice.
		{name: "turned on in game", from: open, inGame: turnOn, to: open, want: "open, " + none, older: "listed, " + none},
		{pumpkin: true, name: "other people", from: people("Notch", "jeb_"), to: people("jeb_", "Dinnerbone"), want: "listed, operators: jeb_, players: Dinnerbone"},
		{name: "other people to nobody", from: people("Notch", "jeb_"), to: open, want: "open, " + none},
		{name: "own backup", from: people("Notch", "jeb_"), inGame: removeAll, own: true, to: people("Notch", "jeb_"), want: "listed, " + none},
		{name: "own backup turned on in game", from: open, inGame: turnOn, own: true, to: open, want: "listed, " + none},
		// Fails closed once: older backups don't tell this from an import.
		{name: "own backup turned off in game", from: listed, inGame: turnOff, own: true, to: listed, want: "open, " + none, older: "listed, " + none},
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
					token, want := "b", tt.want
					if tt.own {
						token = "a"
					}
					if older && tt.older != "" {
						want = tt.older
					}
					b := a.restored(token, older)
					for _, start := range []string{"first", "second"} {
						b.start(tt.to)
						if got := b.lists(); got != want {
							t.Errorf("%s start: %s, want %s", start, got, want)
						}
					}
					if r := b.report(); r != nil && r.Generation != 1 {
						t.Errorf("the lists were not asserted: %+v", r)
					}
				})
			}
		}
	}
}

func TestBedrockAccessOfAMovedWorld(t *testing.T) {
	lists := func(op, name, xuid string) *runtimev1.Access {
		return &runtimev1.Access{Generation: 1, Bedrock: &runtimev1.BedrockAccess{
			Operators: []runtimev1.BedrockPlayer{{XUID: op, Name: "Op" + op}},
			Allowlist: &runtimev1.BedrockAllowlist{Enabled: true, Players: []runtimev1.BedrockPlayer{{Name: name, XUID: xuid}}}}}
	}
	for _, older := range []bool{false, true} {
		a := movedServer{t: t, software: runtimev1.SoftwareBedrock, dir: t.TempDir(), token: "a"}
		a.start(lists("1", "Ann", "2"))
		b := a.restored("b", older)
		b.start(lists("3", "Bob", ""))
		if got, want := b.lists(), "listed, operators: /3, players: Bob Op3/3"; got != want {
			t.Errorf("older %v: %s, want %s", older, got, want)
		}
		// This server's own in-game changes stand, also in its backup.
		writeData(t, b.dir, "allowlist.json", "[]")
		own := b.restored("b", older)
		own.start(lists("3", "Bob", ""))
		if got, want := own.lists(), "listed, operators: /3, players: "; got != want {
			t.Errorf("own backup, older %v: %s, want %s", older, got, want)
		}
	}
}
