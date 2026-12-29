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
	"path"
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
	after func(save int)
	saves int
	// levelFirst saves level.dat before the players, as no known server does.
	levelFirst bool
}

const chestFile = "world/region/r.0.0.mca"

func (s *savingServer) write(name, body string) {
	s.t.Helper()
	p := filepath.Join(s.dir, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p+".new", []byte(body), 0o644)); err != nil {
		s.t.Error(err)
	}
	s.clock = s.clock.Add(time.Second)
	if err := errors.Join(os.Chtimes(p+".new", s.clock, s.clock), os.Rename(p+".new", p)); err != nil {
		s.t.Error(err)
	}
}

func (s *savingServer) WaitForLine(ctx context.Context, cmd string, match func(string) bool) (string, bool, error) {
	saving := strings.HasPrefix(cmd, "save-all")
	if saving {
		s.game.Lock()
		s.saves++
		if s.levelFirst {
			s.write("world/level.dat", "level")
		}
		s.write(s.player, s.bag)
		s.write(chestFile, s.chest)
		if !s.levelFirst {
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
		if h.Typeflag == tar.TypeReg {
			body, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			files[h.Name] = string(body)
		}
	}
}

func (s *savingServer) backup(client func(*http.Client) *http.Client) (agentv1.BackupOperation, map[string]string, string) {
	s.t.Helper()
	s.t.Setenv("QUMINE_BACKUP_ORIGIN", "https://s3.example")
	f := fakes3.New(s.t)
	c := f.Client()
	if client != nil {
		c = client(c)
	}
	var log bytes.Buffer
	m := &Manager{DataDir: s.dir, Console: s, Client: c, Log: slog.New(slog.NewTextHandler(&log, nil))}
	if _, err := m.Start(s.t.Context(), agentv1.BackupRequest{ID: "a", Upload: upload(f, 100, agentv1.MinPartSize, 1<<30)}); err != nil {
		s.t.Fatal(err)
	}
	op := wait(m, "a")
	if op.Phase != agentv1.PhaseSucceeded {
		return op, nil, log.String()
	}
	return op, archived(s.t, f.Object(s.t)), log.String()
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
			op, files, _ := s.backup(func(c *http.Client) *http.Client {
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
	op, files, _ := s.backup(nil)
	if op.Phase != agentv1.PhaseSucceeded || files[chestFile] != "empty chest" || files[player] != "diamonds in the bag" {
		t.Fatalf("op = %+v, chest %q, player %q", op, files[chestFile], files[player])
	}
	if commands, off := s.state(); commands != "save-off,save-all flush,save-all flush,save-on" || off {
		t.Errorf("commands %s, saving off = %v", commands, off)
	}
}

// A server that is never seen to save its players first must still get a
// backup, and not an endless row of saves.
func TestLiveBackupGivesUpOnLatePlayers(t *testing.T) {
	s := newSavingServer(t, "world/playerdata/a.dat")
	s.levelFirst = true
	op, files, log := s.backup(nil)
	if op.Phase != agentv1.PhaseSucceeded || files["world/playerdata/a.dat"] != "empty bag" {
		t.Fatalf("op = %+v", op)
	}
	if s.saves != maxPlayerSaves || !strings.Contains(log, "level=WARN") {
		t.Errorf("%d saves, log:\n%s", s.saves, log)
	}
}

// The game replaces a player's file by renaming two others, so it can be gone
// for a moment. If it stays away, the archive would lose that player.
func TestLiveBackupNeedsEveryPlayer(t *testing.T) {
	const player = "world/playerdata/8667ba71-b85a-4004-af54-457a9734eed7.dat"
	for _, back := range []bool{true, false} {
		t.Run(fmt.Sprintf("comes back %v", back), func(t *testing.T) {
			s := newSavingServer(t, player)
			p := filepath.Join(s.dir, player)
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
			op, files, _ := s.backup(nil)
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

// Linked folders are archived where they really are, once.
func TestLiveBackupWithLinkedFolders(t *testing.T) {
	const player = "world/playerdata/a.dat"
	for link, target := range map[string]string{"world": "main", "world/playerdata": "../people"} {
		t.Run(link, func(t *testing.T) {
			s := newSavingServer(t, player)
			from := filepath.Join(s.dir, link)
			to := filepath.Join(filepath.Dir(from), target)
			if err := errors.Join(os.Rename(from, to), os.Symlink(target, from)); err != nil {
				t.Fatal(err)
			}
			op, files, _ := s.backup(nil)
			where := strings.Replace(player, link, path.Join(path.Dir(link), target), 1)
			if op.Phase != agentv1.PhaseSucceeded || files[where] != "empty bag" {
				t.Fatalf("op = %+v, %s = %q", op, where, files[where])
			}
			if _, ok := files[player]; ok {
				t.Error("the archive has a file below a link, which a restore refuses")
			}
		})
	}
}
