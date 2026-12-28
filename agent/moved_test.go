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
	to := s
	to.dir, to.token = s.t.TempDir(), token
	restoreArchive(s.t, buf.Bytes(), to.dir)
	if older {
		to.olderRuntime()
	}
	return to
}

func restoreArchive(t *testing.T, archive []byte, dir string) {
	t.Helper()
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	defer host.Close()
	_, err := backup.Restore(t.Context(), openDir(t, dir), agentv1.RestoreRequest{
		URL: host.URL + "/backup", Checksum: fmt.Sprintf("sha256:%x", sha256.Sum256(archive)), MaxBytes: 1 << 30,
	}, &fetch.Downloader{Client: host.Client()}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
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

// account checks the allowlist's only entry.
func (s movedServer) account(want string) {
	s.t.Helper()
	name := "whitelist.json"
	if s.software == runtimev1.SoftwarePumpkin {
		name = "data/" + name
	}
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil || strings.Count(string(b), "uuid") != 1 || !strings.Contains(string(b), want) {
		s.t.Errorf("allowlist %s, %v, want only %s", b, err, want)
	}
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

// Where the record is from and how the volume was filled decide what stands,
// here with the same generation and the same host name wherever it can be.
func TestAccessByRecordAndVolume(t *testing.T) {
	const former, now = "11111111-2222-4333-8444-555555555555", uuidJeb // jeb_'s accounts
	java := func(op, opID string, player runtimev1.Player) *runtimev1.Access {
		return &runtimev1.Access{Generation: 1, Operators: []runtimev1.Operator{{UUID: opID, Name: op, Level: 4}},
			Allowlist: &runtimev1.Allowlist{Enabled: true, Enforce: true, Players: []runtimev1.Player{player}}}
	}
	settings := java("Notch", uuidNotch, runtimev1.Player{Name: "jeb_", UUID: uuidJeb})
	byName := java("Notch", uuidNotch, runtimev1.Player{Name: "jeb_"})
	otherByName := java("Dinnerbone", uuidDinn, runtimev1.Player{Name: "jeb_"})
	bedrock := func(op string, player runtimev1.BedrockPlayer) *runtimev1.Access {
		return &runtimev1.Access{Generation: 1, Bedrock: &runtimev1.BedrockAccess{Operators: []runtimev1.BedrockPlayer{{XUID: op, Name: "Op" + op}},
			Allowlist: &runtimev1.BedrockAllowlist{Enabled: true, Players: []runtimev1.BedrockPlayer{player}}}}
	}
	const (
		// In game, the list was turned off, Notch deopped, jeb_ removed and
		// Dinnerbone added.
		allStands  = "open, operators: , players: Dinnerbone"
		listOn     = "listed, operators: , players: Dinnerbone"
		reasserted = "listed, operators: Notch, players: Dinnerbone jeb_"
	)
	for _, tt := range []struct {
		record, volume string
		want, account  string
	}{
		{"none", "untouched", listOn, former}, // the first start with this release
		{"none", "restored by v0.9.0", listOn, now},
		{"none", "restored", listOn, now},
		// Can't be told from an untouched volume, whose accounts must stay.
		{"none", "snapshot", listOn, former},
		{"own", "untouched", allStands, former},
		{"own", "restored by v0.9.0", listOn, former},
		{"own", "restored", listOn, former},
		{"own", "snapshot", allStands, former},
		{"foreign", "untouched", reasserted, former}, // a new token
		{"foreign", "restored by v0.9.0", reasserted, now},
		{"foreign", "restored", reasserted, now},
		{"foreign", "snapshot", reasserted, now},
	} {
		// fill returns this server's volume, after s ran on it, or on the one it is from.
		fill := func(s movedServer, a *runtimev1.Access, inGame func(movedServer)) movedServer {
			t := s.t
			t.Helper()
			s.dir, s.token, s.host = t.TempDir(), "b", "survival-0"
			if tt.record == "foreign" {
				s.token = "a"
				if tt.volume == "snapshot" {
					s.host = "other-0" // names are unique where a snapshot can be used
				}
			}
			s.start(a)
			writeData(t, s.dir, "cache/qumine-runtime", "") // the test's own runtime isn't installed
			inGame(s)
			if tt.record == "none" {
				s.olderRuntime()
			}
			switch tt.volume {
			case "restored", "restored by v0.9.0":
				s = s.restored("b", false)
			case "snapshot":
				dir := t.TempDir()
				if err := os.CopyFS(dir, os.DirFS(s.dir)); err != nil {
					t.Fatal(err)
				}
				s.dir = dir
			}
			if tt.volume == "restored by v0.9.0" {
				if err := os.Remove(filepath.Join(s.dir, datadir.Host)); err != nil {
					t.Fatal(err)
				}
			}
			s.token, s.host = "b", "survival-0"
			return s
		}
		for _, software := range []runtimev1.SoftwareType{runtimev1.SoftwarePaper, runtimev1.SoftwarePumpkin} {
			t.Run(fmt.Sprint(tt.record, "/", tt.volume, "/", software), func(t *testing.T) {
				t.Parallel()
				from := movedServer{t: t, software: software, players: accounts{"jeb_": former}}
				s := fill(from, settings, func(s movedServer) {
					s.switchList(false)
					dir := s.dir
					if software == runtimev1.SoftwarePumpkin {
						dir = filepath.Join(dir, "data")
					}
					writeData(t, dir, "ops.json", "[]")
					writeData(t, dir, "whitelist.json", `[{"uuid":"`+uuidDinn+`","name":"Dinnerbone"}]`)
				})
				for _, start := range []string{"first", "second"} {
					s.start(settings)
					if got := s.lists(); got != tt.want {
						t.Errorf("%s start: %s, want %s", start, got, tt.want)
					}
				}
				s = fill(from, byName, func(movedServer) {})
				s.players = accounts{"jeb_": now}
				s.start(otherByName)
				if got, want := s.lists(), "listed, operators: Dinnerbone, players: jeb_"; got != want {
					t.Errorf("other settings: %s, want %s", got, want)
				}
				s.account(tt.account)
				if got := s.differences(); got != "" {
					t.Errorf("differences %q", got)
				}
			})
		}
		t.Run(tt.record+"/"+tt.volume+"/Bedrock", func(t *testing.T) {
			t.Parallel()
			from := movedServer{t: t, software: runtimev1.SoftwareBedrock}
			ann, bob := runtimev1.BedrockPlayer{Name: "Ann", XUID: "2"}, runtimev1.BedrockPlayer{Name: "Bob"}
			s := fill(from, bedrock("3", ann), func(s movedServer) {
				writeData(t, s.dir, "permissions.json", "[]")
				writeData(t, s.dir, "allowlist.json", `[{"name":"Guest","xuid":"7"}]`)
			})
			s.start(bedrock("3", ann))
			want := "listed, operators: , players: Guest/7" // every start sets the switch
			if tt.want == reasserted {
				want = "listed, operators: /3, players: Ann/2 Guest/7 Op3/3"
			}
			if got := s.lists(); got != want {
				t.Errorf("%s, want %s", got, want)
			}
			s = fill(from, bedrock("3", bob), func(s movedServer) {
				writeData(t, s.dir, "allowlist.json", `[{"name":"Bob","xuid":"5"},{"name":"Op3","xuid":"3"}]`)
				if err := (&access.BedrockManager{Dir: openDir(t, s.dir)}).Learn(); err != nil {
					t.Fatal(err)
				}
			})
			s.start(bedrock("4", bob))
			want = "listed, operators: /4, players: Bob/5 Op4/4"
			if tt.account == now {
				want = "listed, operators: /4, players: Bob Op4/4"
			}
			if got := s.lists(); got != want {
				t.Errorf("other settings: %s, want %s", got, want)
			}
		})
	}
}

// The archives were made by v0.9.0's own code. Their allowlist has jeb_, or
// Bob on Bedrock, by name alone. The name has changed hands since.
func TestAccessOfV090Archives(t *testing.T) {
	java := &runtimev1.Access{Generation: 1, Allowlist: &runtimev1.Allowlist{Enabled: true, Enforce: true, Players: []runtimev1.Player{{Name: "jeb_"}}}}
	bob := &runtimev1.Access{Generation: 1, Bedrock: &runtimev1.BedrockAccess{Allowlist: &runtimev1.BedrockAllowlist{Enabled: true, Players: []runtimev1.BedrockPlayer{{Name: "Bob"}}}}}
	for _, software := range []runtimev1.SoftwareType{runtimev1.SoftwarePaper, runtimev1.SoftwarePumpkin, runtimev1.SoftwareBedrock} {
		data, err := os.ReadFile("testdata/v0.9.0/" + string(software) + ".tar.zst")
		if err != nil {
			t.Fatal(err)
		}
		for _, volume := range []string{"restored", "restored by v0.9.0", "restored by v0.9.0, first start killed", "restored after a killed restore", "untouched"} {
			t.Run(string(software)+"/"+volume, func(t *testing.T) {
				s := movedServer{t: t, software: software, dir: t.TempDir(), token: "b", players: accounts{"jeb_": uuidNotch}}
				restoreArchive(t, data, s.dir)
				a, known := java, volume == "untouched"
				if software == runtimev1.SoftwareBedrock {
					a = bob
				}
				if volume == "restored after a killed restore" {
					writeData(t, s.dir, datadir.Host, "host-b")
					writeData(t, s.dir, datadir.Restoring, "")
					restoreArchive(t, data, s.dir)
				} else if volume != "restored" {
					if err := os.Remove(filepath.Join(s.dir, datadir.Host)); err != nil {
						t.Fatal(err)
					}
				}
				if strings.Contains(volume, "killed") {
					if err := noteHost(openDir(t, s.dir), "host-b"); err != nil {
						t.Fatal(err)
					}
				}
				if known || strings.Contains(volume, "killed") {
					writeData(t, s.dir, "cache/qumine-runtime", "")
				}
				s.start(a)
				if software == runtimev1.SoftwareBedrock {
					if got, want := s.lists(), map[bool]string{true: "Bob/5", false: "Bob"}[known]; got != "listed, operators: , players: "+want {
						t.Errorf("%s, want %s", got, want)
					}
					return
				}
				s.account(map[bool]string{true: uuidJeb, false: uuidNotch}[known])
				if got := s.differences(); got != "" {
					t.Errorf("differences %q", got)
				}
			})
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
		s.account(uuidJeb)
	})
	t.Run("another server looks names up itself", func(t *testing.T) {
		s := server(t, named)
		// Of the same name, in another namespace.
		b := s.restored("b", false)
		b.players = accounts{"jeb_": uuidNotch}
		check(t, b, named, "listed, operators: , players: jeb_", "")
		b.account(uuidNotch)
		// From a snapshot, which has every file.
		s.token, s.host, s.players = "c", "other-0", b.players
		check(t, s, named, "listed, operators: , players: jeb_", "")
		s.account(uuidNotch)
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
