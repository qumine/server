package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klauspost/compress/zstd"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/archive"
	"github.com/qumine/server/fakes3"
)

// savingServer is a fakeConsole that writes a world as the game does:
// level.dat after the players. Between a chest and a player's inventory,
// diamonds must never double or get lost.
type savingServer struct {
	fakeConsole
	t      *testing.T
	game   sync.Mutex // the game does one thing at a time
	dir    string
	player string // the file with the inventory
	clock  time.Time
	chest  string // what the game has in memory
	bag    string
	// after runs once a save was confirmed, with its number.
	after   func(save int)
	saves   int
	keepOld bool // keep the previous version of a player's file, as from 1.16
	frozen  bool // the clock stands still, as far as file times can tell
	noLevel bool // a save confirms without writing level.dat
}

const chestFile = "world/region/r.0.0.mca"

func (s *savingServer) write(name, body string) {
	s.t.Helper()
	p := filepath.Join(s.dir, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p+".new", []byte(body), 0o644)); err != nil {
		s.t.Error(err)
	}
	if !s.frozen {
		s.clock = s.clock.Add(time.Second)
	}
	if err := os.Chtimes(p+".new", s.clock, s.clock); err != nil {
		s.t.Error(err)
	}
	if s.keepOld && name == s.player {
		_ = os.Rename(p, p+"_old") // not there on the first save
	}
	if err := os.Rename(p+".new", p); err != nil {
		s.t.Error(err)
	}
}

func (s *savingServer) WaitForLine(ctx context.Context, cmd string, match func(string) bool) (string, bool, error) {
	saving := strings.HasPrefix(cmd, "save-all")
	if saving {
		s.game.Lock()
		s.saves++
		s.write(s.player, s.bag)
		s.write(chestFile, s.chest)
		if !s.noLevel {
			s.write("world/level.dat", "level")
		}
		s.game.Unlock()
	}
	line, sent, err := s.fakeConsole.WaitForLine(ctx, cmd, match)
	if saving && err == nil && s.after != nil {
		s.after(s.saves)
	}
	return line, sent, err
}

// take moves the diamonds out of the chest and leaves the game, which writes
// the player's file although saving is off.
func (s *savingServer) takeAndLeave() {
	s.game.Lock()
	defer s.game.Unlock()
	s.chest, s.bag = "empty chest", "diamonds in the bag"
	s.write(s.player, s.bag)
}

func newSavingServer(t *testing.T, player string) *savingServer {
	s := &savingServer{t: t, player: player, clock: time.Now().Add(-time.Hour), chest: "diamonds in the chest", bag: "empty bag"}
	s.dir = writeDir(t, map[string][]byte{
		"server.properties": []byte("level-name=world\n"),
		// Uploaded before the walk reaches world/.
		"plugins/big.jar": randomBytes(agentv1.MinPartSize + 1<<20),
	})
	s.write("world/level.dat", "level")
	s.write(player, "from an earlier session")
	return s
}

// onFirstPart runs f when the first part of the archive is uploaded.
func onFirstPart(c *http.Client, f func()) *http.Client {
	var once sync.Once
	next := c.Transport
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		once.Do(f)
		return next.RoundTrip(r)
	})}
}

// archived returns the regular files of an archive and fails on a name that
// comes twice.
func archived(t *testing.T, object []byte) map[string]string {
	t.Helper()
	zr, err := zstd.NewReader(bytes.NewReader(object))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	files, seen := map[string]string{}, map[string]bool{}
	for tr := tar.NewReader(zr); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		if seen[h.Name] {
			t.Errorf("%s is in the archive twice", h.Name)
		}
		seen[h.Name] = true
		if h.Typeflag == tar.TypeSymlink {
			files[h.Name] = "-> " + h.Linkname
		}
		if h.Typeflag == tar.TypeReg {
			body, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			files[h.Name] = string(body)
		}
	}
}

func (s *savingServer) backup(client func(*http.Client) *http.Client) (agentv1.BackupOperation, map[string]string) {
	s.t.Helper()
	s.t.Setenv("QUMINE_BACKUP_ORIGIN", "https://s3.example")
	f := fakes3.New(s.t)
	c := f.Client()
	if client != nil {
		c = client(c)
	}
	m := &Manager{DataDir: s.dir, Console: s, Client: c}
	if _, err := m.Start(s.t.Context(), agentv1.BackupRequest{ID: "a", Upload: upload(f, 100, agentv1.MinPartSize, 1<<30)}); err != nil {
		s.t.Fatal(err)
	}
	op := wait(m, "a")
	if op.Phase != agentv1.PhaseSucceeded {
		return op, nil
	}
	return op, archived(s.t, f.Object(s.t))
}

// The game writes a player's files when they leave and every few minutes, also
// while saving is off. The archive must still match the world.
func TestLiveBackupTakesThePlayersOfTheSave(t *testing.T) {
	for name, player := range map[string]string{
		"up to 1.7.5":     "world/players/Steve.dat",
		"1.7.6 to 1.21":   "world/playerdata/8667ba71-b85a-4004-af54-457a9734eed7.dat",
		"from 26.1":       "world/players/data/8667ba71-b85a-4004-af54-457a9734eed7.dat",
		"statistics":      "world/stats/8667ba71-b85a-4004-af54-457a9734eed7.json",
		"advancements":    "world/advancements/8667ba71-b85a-4004-af54-457a9734eed7.json",
		"file of a mod":   "world/playerdata/Steve.baub",
		"folder of a mod": "world/playerdata/mod/Steve.dat",
	} {
		t.Run(name, func(t *testing.T) {
			s := newSavingServer(t, player)
			newcomer := filepath.Join(filepath.Dir(player), "newcomer.dat")
			op, files := s.backup(func(c *http.Client) *http.Client {
				return onFirstPart(c, func() {
					s.takeAndLeave()
					s.write(newcomer, "joined after the save")
				})
			})
			if op.Phase != agentv1.PhaseSucceeded {
				t.Fatalf("op = %+v", op)
			}
			if files[chestFile] != "diamonds in the chest" || files[player] != "empty bag" {
				t.Errorf("chest %q, player %q", files[chestFile], files[player])
			}
			if body, ok := files[newcomer]; ok {
				t.Errorf("the archive has a player who joined after the save: %q", body)
			}
			if commands, off := s.state(); commands != "save-off,save-all flush,save-on" || off {
				t.Errorf("commands %s, saving off = %v", commands, off)
			}
		})
	}
}

// A player can leave between the save and the moment their file is read. That
// file is newer than level.dat, which a save writes after the players.
func TestLiveBackupSavesAgainForALatePlayer(t *testing.T) {
	const player = "world/playerdata/8667ba71-b85a-4004-af54-457a9734eed7.dat"
	s := newSavingServer(t, player)
	s.after = func(save int) {
		if save == 1 {
			s.takeAndLeave()
		}
	}
	op, files := s.backup(nil)
	if op.Phase != agentv1.PhaseSucceeded || files[chestFile] != "empty chest" || files[player] != "diamonds in the bag" {
		t.Fatalf("op = %+v, chest %q, player %q", op, files[chestFile], files[player])
	}
	if commands, off := s.state(); commands != "save-off,save-all flush,save-all flush,save-on" || off {
		t.Errorf("commands %s, saving off = %v", commands, off)
	}
}

// A backup that is known not to fit together must not replace a good one.
func TestLiveBackupFailsIfSomebodyAlwaysLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSavingServer(t, "world/playerdata/a.dat")
		s.after = func(int) { s.takeAndLeave() }
		start := time.Now()
		err := s.save(t)
		if err == nil || !strings.Contains(err.Error(), "try the backup again") {
			t.Fatalf("err = %v", err)
		}
		if s.saves < 5 || time.Since(start) > playerSaveLimit+saveTimeout {
			t.Errorf("%d saves in %v", s.saves, time.Since(start))
		}
	})
}

// save runs the part of a live backup before the archive.
func (s *savingServer) save(t *testing.T) error {
	m := &Manager{DataDir: s.dir, Console: s}
	players := &playerFiles{dir: s.dir, log: m.log()}
	defer players.close()
	_, err := m.saveOffAndFlush(t.Context(), m.log(), players)
	return err
}

// File times are only as fine as the kernel's clock tick. A player who leaves
// within it still shows, since the game keeps the previous version: here that
// is the one of the save.
func TestLiveBackupSeesALatePlayerWithoutTheClock(t *testing.T) {
	for _, first := range []bool{false, true} {
		t.Run(fmt.Sprintf("first visit %v", first), func(t *testing.T) {
			const player = "world/playerdata/8667ba71-b85a-4004-af54-457a9734eed7.dat"
			s := newSavingServer(t, player)
			s.keepOld = true
			if first {
				if err := os.Remove(filepath.Join(s.dir, player)); err != nil {
					t.Fatal(err)
				}
			}
			s.after = func(save int) {
				if s.frozen = save == 1; s.frozen {
					s.takeAndLeave()
					s.frozen = false
				}
			}
			op, files := s.backup(nil)
			if op.Phase != agentv1.PhaseSucceeded || files[chestFile] != "empty chest" || files[player] != "diamonds in the bag" {
				t.Fatalf("op = %+v, chest %q, player %q", op, files[chestFile], files[player])
			}
			if s.saves != 2 {
				t.Errorf("%d saves", s.saves)
			}
		})
	}
}

// Everyone who is online has the time of the save, down to the clock tick.
// That alone must not cause another one.
func TestLiveBackupSavesOnceForPlayersOnline(t *testing.T) {
	for _, keepOld := range []bool{false, true} {
		s := newSavingServer(t, "world/playerdata/a.dat")
		s.keepOld = keepOld
		s.write(s.player, "an autosave")
		s.write("world/level.dat", "an autosave")
		s.clock = s.clock.Add(time.Second)
		s.frozen = true
		if op, _ := s.backup(nil); op.Phase != agentv1.PhaseSucceeded || s.saves != 1 {
			t.Errorf("keepOld %v: %d saves, op = %+v", keepOld, s.saves, op)
		}
	}
}

// Without a new level.dat, nothing tells whether the players fit the world,
// and the save did not do what the server confirmed.
func TestLiveBackupNeedsANewLevel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSavingServer(t, "world/playerdata/a.dat")
		s.noLevel = true
		if err := s.save(t); err == nil || !strings.Contains(err.Error(), "level.dat") {
			t.Errorf("err = %v", err)
		}
	})
}

// Also without any player: a world without level.dat is no backup.
func TestLiveBackupNeedsANewLevelWithoutPlayers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSavingServer(t, "world/playerdata/a.dat")
		if err := errors.Join(os.Remove(filepath.Join(s.dir, s.player)), os.Remove(filepath.Join(s.dir, "world/level.dat"))); err != nil {
			t.Fatal(err)
		}
		m := &Manager{DataDir: s.dir, Console: &fakeConsole{}}
		players := &playerFiles{dir: s.dir, log: m.log()}
		defer players.close()
		if _, err := m.saveOffAndFlush(t.Context(), m.log(), players); err == nil || !strings.Contains(err.Error(), "level.dat") {
			t.Errorf("err = %v", err)
		}
	})
}

// onErr calls f when the context is asked the nth time whether it is done,
// which Freeze does for every file it lists.
type onErr struct {
	context.Context
	n int
	f func()
}

func (c *onErr) Err() error {
	if c.n--; c.n == 0 {
		c.f()
	}
	return c.Context.Err()
}

// A player on their first visit has no previous version yet when the folder is
// listed. They take the diamonds and leave while the statistics are listed,
// and all of that within one tick of the clock.
func TestLiveBackupSeesAFirstVisitEndWhileItLists(t *testing.T) {
	const player = "world/playerdata/8667ba71-b85a-4004-af54-457a9734eed7.dat"
	s := newSavingServer(t, player)
	s.write("world/stats/other.json", "{}")
	if err := os.Remove(filepath.Join(s.dir, player)); err != nil {
		t.Fatal(err)
	}
	s.keepOld = true
	p := &playerFiles{dir: s.dir, log: slog.New(slog.DiscardHandler)}
	defer p.close()
	if err := p.expect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.WaitForLine(t.Context(), "save-all flush", func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	s.frozen = true
	left := false
	// Listed are playerdata, the player, then stats.
	again, err := p.read(&onErr{Context: t.Context(), n: 3, f: func() { left = true; s.takeAndLeave() }})
	if err != nil || !left || !again {
		t.Errorf("again = %v, err = %v, left = %v", again, err, left)
	}
}

// The same visit, but the file stays away after it was listed.
func TestLiveBackupNeedsAFileThatItListed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const player = "world/playerdata/8667ba71-b85a-4004-af54-457a9734eed7.dat"
		s := newSavingServer(t, player)
		s.write("world/stats/other.json", "{}")
		file := filepath.Join(s.dir, player)
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		p := &playerFiles{dir: s.dir, log: slog.New(slog.DiscardHandler)}
		defer p.close()
		if err := p.expect(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.WaitForLine(t.Context(), "save-all flush", func(string) bool { return true }); err != nil {
			t.Fatal(err)
		}
		_, err := p.read(&onErr{Context: t.Context(), n: 3, f: func() {
			if err := os.Rename(file, file+"_old"); err != nil {
				t.Error(err)
			}
		}})
		if err == nil || !strings.Contains(err.Error(), player) {
			t.Errorf("err = %v", err)
		}
	})
}

// Restores and imports keep file times, and a clock can have been wrong. A
// file that this save didn't touch says nothing about it.
func TestLiveBackupIgnoresOldFilesFromTheFuture(t *testing.T) {
	for _, name := range []string{"world/stats/other.json", "world/playerdata/other.dat", "world/playerdata/other.dat_old"} {
		s := newSavingServer(t, "world/playerdata/a.dat")
		s.write(name, "{}")
		future := time.Now().Add(24 * time.Hour)
		if err := os.Chtimes(filepath.Join(s.dir, name), future, future); err != nil {
			t.Fatal(err)
		}
		if op, files := s.backup(nil); op.Phase != agentv1.PhaseSucceeded || s.saves != 1 || files[name] != "{}" {
			t.Errorf("%s: %d saves, op = %+v", name, s.saves, op)
		}
	}
}

// Some mods copy the previous version instead of renaming it. That alone must
// not make every backup fail.
func TestLiveBackupWithCopiedPreviousVersions(t *testing.T) {
	s := newSavingServer(t, "world/playerdata/a.dat")
	s.after = func(int) {
		now := s.clock
		s.clock = s.clock.Add(-2 * time.Second) // written with the player, before level.dat
		s.write(s.player+"_old", "a copy")
		s.clock = now
	}
	if op, _ := s.backup(nil); op.Phase != agentv1.PhaseSucceeded || s.saves != 1 {
		t.Errorf("%d saves, op = %+v", s.saves, op)
	}
}

func TestLiveBackupStopsWhileItListsPlayers(t *testing.T) {
	s := newSavingServer(t, "world/playerdata/a.dat")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := (&playerFiles{dir: s.dir, log: slog.New(slog.DiscardHandler)}).expect(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestLiveBackupNeedsSpaceForThePlayers(t *testing.T) {
	s := newSavingServer(t, "world/playerdata/a.dat")
	p := &playerFiles{dir: s.dir, log: slog.New(slog.DiscardHandler), part: 1 << 20,
		space: func(string) (int64, bool) { return playerSpace + 1<<20 + 5, true }}
	if err := p.expect(t.Context()); err == nil || !strings.Contains(err.Error(), "free space") {
		t.Errorf("err = %v", err)
	}
	if s.saves != 0 {
		t.Error("saved without space for the backup")
	}
}

// The game replaces a player's file by renaming two others, so it can be gone
// for a moment. If it stays away, the archive would lose that player.
func TestLiveBackupNeedsEveryPlayer(t *testing.T) {
	const player = "world/playerdata/8667ba71-b85a-4004-af54-457a9734eed7.dat"
	for _, c := range []struct{ back, first bool }{{true, false}, {false, false}, {false, true}} {
		back := c.back
		t.Run(fmt.Sprintf("comes back %v, first visit %v", back, c.first), func(t *testing.T) {
			s := newSavingServer(t, player)
			p := filepath.Join(s.dir, player)
			if c.first {
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			}
			s.after = func(save int) {
				if save > 1 {
					return
				}
				if err := os.Rename(p, p+"_old"); err != nil {
					t.Error(err)
				}
				if back {
					time.AfterFunc(50*time.Millisecond, s.takeAndLeave)
				}
			}
			op, files := s.backup(nil)
			switch {
			case back && (op.Phase != agentv1.PhaseSucceeded || files[chestFile] != "empty chest" || files[player] != "diamonds in the bag"):
				t.Errorf("op = %+v, chest %q, player %q", op, files[chestFile], files[player])
			case !back && (op.Phase != agentv1.PhaseFailed || !strings.Contains(op.Message, player)):
				t.Errorf("op = %+v", op)
			}
			if _, off := s.state(); off {
				t.Error("saving stayed off")
			}
		})
	}
}

// Before 1.10, the agent waits after the save until the chunks are written.
// Players can leave meanwhile.
func TestLiveBackupReadsPlayersBeforeItWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const player = "world/playerdata/a.dat"
		s := newSavingServer(t, player)
		s.after = func(int) { time.AfterFunc(time.Second, s.takeAndLeave) }
		players := &playerFiles{dir: s.dir, log: slog.New(slog.DiscardHandler)}
		defer players.close()
		m := &Manager{DataDir: s.dir, Console: s, NoFlush: true}
		if _, err := m.saveOffAndFlush(t.Context(), m.log(), players); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(s.dir, player)); err != nil || string(got) != "diamonds in the bag" {
			t.Fatalf("the player did not leave during the wait: %q, %v", got, err)
		}
		var object bytes.Buffer
		if err := archive.CreateFrozen(t.Context(), s.dir, &object, m.log(), players.frozen); err != nil {
			t.Fatal(err)
		}
		if files := archived(t, object.Bytes()); files[player] != "empty bag" || files[chestFile] != "diamonds in the chest" {
			t.Errorf("chest %q, player %q", files[chestFile], files[player])
		}
	})
}

// Links stay in the archive, and what they point to is read with the others.
func TestLiveBackupWithLinks(t *testing.T) {
	for name, c := range map[string]struct{ player, link, target, real string }{
		"world":         {"world/playerdata/a.dat", "world", "main", "main/playerdata/a.dat"},
		"folder":        {"world/playerdata/a.dat", "world/playerdata", "../people", "people/a.dat"},
		"nested folder": {"world/players/data/a.dat", "world/players/data", "../people", "world/people/a.dat"},
		"one file":      {"world/playerdata/a.dat", "world/playerdata/a.dat", "../a.dat", "world/a.dat"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSavingServer(t, c.player)
			from, to := filepath.Join(s.dir, c.link), filepath.Join(s.dir, filepath.Dir(c.link), c.target)
			if err := errors.Join(os.Rename(from, to), os.Symlink(c.target, from)); err != nil {
				t.Fatal(err)
			}
			s.player = c.real // the fake would replace a link by a file
			op, files := s.backup(func(cl *http.Client) *http.Client { return onFirstPart(cl, s.takeAndLeave) })
			if op.Phase != agentv1.PhaseSucceeded || files[c.real] != "empty bag" {
				t.Fatalf("op = %+v, %s = %q", op, c.real, files[c.real])
			}
			if files[c.link] != "-> "+c.target {
				t.Errorf("the link is %q", files[c.link])
			}
			if _, ok := files[c.player]; ok && c.player != c.link {
				t.Error("the archive has a file below a link, which a restore refuses")
			}
		})
	}
}
