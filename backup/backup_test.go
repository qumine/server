package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klauspost/compress/zstd"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fakes3"
	"github.com/qumine/server/fetch"
)

const testPart = 64 << 10

func upload(f *fakes3.Server, parts int, partSize, maxBytes int64) agentv1.Upload {
	return agentv1.Upload{PartURLs: f.PartURLs("https://s3.example", parts), PartSize: partSize, MaxBytes: maxBytes}
}

func levelDat(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../world/testdata/level.dat")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func TestUploaderParts(t *testing.T) {
	for _, c := range []struct {
		name  string
		size  int
		spool bool
		want  []int
	}{
		{"remainder in the last part", 3*testPart + 123, false, []int{testPart, testPart, testPart, 123}},
		{"spooled", 3*testPart + 123, true, []int{testPart, testPart, testPart, 123}},
		{"exact multiple", 2 * testPart, false, []int{testPart, testPart}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := fakes3.New(t)
			data := randomBytes(c.size)
			var progress []int
			u, err := newUploader(t.Context(), f.Client(), "https://s3.example", upload(f, 10, testPart, 1<<30), "", func(_ int64, parts int) {
				progress = append(progress, parts)
			})
			if err != nil {
				t.Fatal(err)
			}
			spoolDir := t.TempDir()
			if c.spool {
				// Parts this small would stay in memory.
				if u.part, err = newFileBuffer(spoolDir); err != nil {
					t.Fatal(err)
				}
			}
			for rest := data; len(rest) > 0; {
				n := min(len(rest), 7777)
				if _, err := u.Write(rest[:n]); err != nil {
					t.Fatal(err)
				}
				rest = rest[n:]
			}
			if err := u.Close(); err != nil {
				t.Fatal(err)
			}
			if got := f.Parts(); !slices.Equal(got, c.want) {
				t.Errorf("part sizes = %v, want %v", got, c.want)
			}
			if !bytes.Equal(f.Object(t), data) {
				t.Error("object differs")
			}
			sum := sha256.Sum256(data)
			if got := u.sha.Sum(nil); !bytes.Equal(got, sum[:]) || u.total != int64(len(data)) || u.parts != len(c.want) {
				t.Errorf("sha %x size %d parts %d", got, u.total, u.parts)
			}
			if len(progress) != len(c.want) || progress[len(progress)-1] != len(c.want) {
				t.Errorf("progress = %v", progress)
			}
			if entries, _ := os.ReadDir(spoolDir); len(entries) != 0 {
				t.Errorf("spool file left behind: %v", entries)
			}
		})
	}
}

func TestUploaderLimits(t *testing.T) {
	f := fakes3.New(t)
	// MaxBytes below the part capacity.
	u, _ := newUploader(t.Context(), f.Client(), "https://s3.example", upload(f, 10, testPart, 1000), "", nil)
	if _, err := u.Write(randomBytes(1001)); !errors.Is(err, errTooLarge) {
		t.Fatalf("err = %v", err)
	}
	// Part capacity below MaxBytes: nothing beyond the last part URL.
	u, _ = newUploader(t.Context(), f.Client(), "https://s3.example", upload(f, 2, testPart, 1<<30), "", nil)
	if _, err := u.Write(randomBytes(2*testPart + 1)); !errors.Is(err, errTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if f.PutCount() != 0 {
		t.Errorf("uploaded %d parts of an archive known to be too large", f.PutCount())
	}
}

func TestUploaderRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := fakes3.New(t)
		f.FailOnce[2] = true
		u, _ := newUploader(t.Context(), f.Client(), "https://s3.example", upload(f, 4, testPart, 1<<30), "", nil)
		data := randomBytes(2*testPart + 5)
		if _, err := u.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := u.Close(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(f.Object(t), data) {
			t.Error("object differs after a retried part")
		}

		denied := fakes3.New(t)
		denied.Reject = http.StatusForbidden
		u, _ = newUploader(t.Context(), denied.Client(), "https://s3.example", upload(denied, 4, testPart, 1<<30), "", nil)
		if _, err := u.Write(randomBytes(10)); err != nil {
			t.Fatal(err)
		}
		err := u.Close()
		if err == nil || !strings.Contains(err.Error(), "HTTP 403") || strings.Contains(err.Error(), "Signature=") {
			t.Fatalf("err = %v", err)
		}
		if denied.PutCount() != 1 {
			t.Errorf("403 retried: %d requests", denied.PutCount())
		}
	})
}

// A store that stops answering fails each attempt at its deadline, so a
// live backup cannot keep saving off.
func TestUploaderGivesUpOnAStalledStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		release := make(chan struct{})
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			<-release
		}))
		t.Cleanup(func() { close(release) })
		u, _ := newUploader(t.Context(), srv.Client(), "https://s3.example", agentv1.Upload{PartURLs: []string{"https://s3.example/part?partNumber=1"}, PartSize: testPart, MaxBytes: 1 << 30}, "", nil)
		if _, err := u.Write(randomBytes(testPart / 2)); err != nil {
			t.Fatal(err)
		}
		err := u.Close()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
		if attempts.Load() != 4 {
			t.Errorf("%d attempts, want 4", attempts.Load())
		}
	})
}

// A redirect would turn the PUT into a GET, whose 200 does not store the
// part: the attempt fails.
func TestUploaderRefusesRedirects(t *testing.T) {
	var gets atomic.Int32
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		gets.Add(1)
	}))
	u, _ := newUploader(t.Context(), srv.Client(), "https://s3.example", agentv1.Upload{PartURLs: []string{"https://s3.example/part?partNumber=1"}, PartSize: testPart, MaxBytes: 1 << 30}, "", nil)
	if _, err := u.Write(randomBytes(10)); err != nil {
		t.Fatal(err)
	}
	if err := u.Close(); err == nil || !strings.Contains(err.Error(), "HTTP 302") {
		t.Fatalf("err = %v", err)
	}
	if gets.Load() != 0 {
		t.Error("followed the redirect")
	}
}

func TestValidateRequest(t *testing.T) {
	good := agentv1.BackupRequest{ID: "b1", Upload: agentv1.Upload{PartURLs: []string{"https://s3/x?partNumber=1"}, PartSize: agentv1.MinPartSize, MaxBytes: 1 << 30}}
	if err := validateRequest(good, ""); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*agentv1.BackupRequest){
		"slash id":   func(r *agentv1.BackupRequest) { r.ID = "a/b" },
		"no parts":   func(r *agentv1.BackupRequest) { r.Upload.PartURLs = nil },
		"too many":   func(r *agentv1.BackupRequest) { r.Upload.PartURLs = slices.Repeat(r.Upload.PartURLs, 10001) },
		"small part": func(r *agentv1.BackupRequest) { r.Upload.PartSize = agentv1.MinPartSize - 1 },
		"large part": func(r *agentv1.BackupRequest) { r.Upload.PartSize = agentv1.MaxPartSize + 1 },
		"no max":     func(r *agentv1.BackupRequest) { r.Upload.MaxBytes = 0 },
		"ftp url":    func(r *agentv1.BackupRequest) { r.Upload.PartURLs = []string{"ftp://x/y"} },
	} {
		r := good
		mutate(&r)
		if err := validateRequest(r, ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// fakeConsole answers save commands like a vanilla or Paper server.
type fakeConsole struct {
	mu        sync.Mutex
	commands  []string
	saveOff   bool
	failSave  bool
	noSaveAll bool // answers save-all like Folia
	chat      bool // players imitate every answer before it comes
	old       bool // answers like Forge 1.12.2, formatting codes included
	bukkit    bool // answers like Paper 1.7.10
	// saveOnFailures is how many save-on writes fail, like a stalled stdin.
	saveOnFailures int
	// silentSaveOns is how many written save-ons go unanswered.
	silentSaveOns int
	gate          chan struct{} // blocks "save-all flush" until closed
	// hold withholds the answer to this command, which the server
	// processed, until ctx ends; held is closed when it arrives.
	hold string
	held chan struct{}
	// dir is the data directory, where a save writes level.dat.
	dir string
}

var chat = []string{
	"[12:00:00] [Server thread/INFO]: <Steve> Saving is already turned off",
	"[12:00:00] [Server thread/INFO]: [Not Secure] <Steve> Unknown or incomplete command",
	"[12:00:00 INFO]: <Steve> Saved the game",
	"[12:00:00] [Server thread/INFO]: [Steve: Saving is already turned on]",
}

var oldAnswers = strings.NewReplacer(
	"Automatic saving is now disabled", "Turned off world auto-saving§r",
	"Saving is already turned off", "§cSaving is already turned off§r",
	"Automatic saving is now enabled", "Turned on world auto-saving§r",
	"Unable to save the game", "§cSaving failed: §r§cdisk full§r",
	"Saved the game", "Saved the world§r")

var bukkitAnswers = strings.NewReplacer(
	"Automatic saving is now disabled", "CONSOLE: Disabled level saving..",
	"Automatic saving is now enabled", "CONSOLE: Enabled level saving..",
	"Saved the game", "CONSOLE: Save complete.")

func (c *fakeConsole) Running() bool { return true }

func (c *fakeConsole) WaitForLine(ctx context.Context, cmd string, match func(string) bool) (string, bool, error) {
	c.mu.Lock()
	if cmd == "save-on" && c.saveOnFailures > 0 {
		c.saveOnFailures--
		c.mu.Unlock()
		return "", false, errors.New("write |1: i/o timeout")
	}
	if cmd == "save-on" && c.silentSaveOns > 0 {
		c.silentSaveOns--
		c.commands = append(c.commands, cmd)
		c.mu.Unlock()
		<-ctx.Done()
		return "", true, ctx.Err()
	}
	c.mu.Unlock()
	line, err := c.answer(ctx, cmd)
	if err != nil {
		return "", true, err
	}
	if c.old {
		line = oldAnswers.Replace(line)
	}
	if c.bukkit {
		line = bukkitAnswers.Replace(line)
	}
	if c.chat {
		for _, l := range chat {
			if match(l) {
				return l, true, nil
			}
		}
	}
	if !match(line) {
		return "", true, errors.New("the answer was not accepted: " + line)
	}
	return line, true, nil
}

func (c *fakeConsole) answer(ctx context.Context, cmd string) (string, error) {
	c.mu.Lock()
	c.commands = append(c.commands, cmd)
	c.mu.Unlock()
	if cmd == c.hold {
		c.mu.Lock()
		if cmd == "save-off" {
			c.saveOff = true
		}
		c.mu.Unlock()
		close(c.held)
		<-ctx.Done()
		return "", ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch cmd {
	case "save-off":
		if c.saveOff {
			return "[12:00:00 INFO]: Saving is already turned off", nil
		}
		c.saveOff = true
		return "[12:00:00] [Server thread/INFO]: Automatic saving is now disabled", nil
	case "save-on":
		c.saveOff = false
		return "[12:00:00 INFO]: Automatic saving is now enabled", nil
	case "save-all", "save-all flush":
		if c.gate != nil {
			c.mu.Unlock()
			<-c.gate
			c.mu.Lock()
		}
		if c.failSave {
			return "[12:00:00] [Server thread/INFO]: Unable to save the game (is there enough disk space?)", nil
		}
		if c.noSaveAll {
			return "[16:45:49 INFO]: System chat: Unknown or incomplete command. See below for error", nil
		}
		if err := c.writeLevel(); err != nil {
			return "", err
		}
		return "[12:00:00] [Server thread/INFO]: Saved the game", nil
	}
	return "", errors.New("unexpected command " + cmd)
}

func (c *fakeConsole) writeLevel() error {
	if c.dir == "" {
		return nil
	}
	level := filepath.Join(c.dir, "world/level.dat")
	body, err := os.ReadFile(level)
	if err != nil {
		return err
	}
	if err := os.WriteFile(level+".new", body, 0o644); err != nil {
		return err
	}
	return os.Rename(level+".new", level)
}

func (c *fakeConsole) state() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.commands, ","), c.saveOff
}

func dataDir(t *testing.T) string {
	t.Helper()
	return writeDir(t, map[string][]byte{
		"server.properties":      []byte("level-name=world\n"),
		"world/level.dat":        levelDat(t),
		"world/region/r.0.0.mca": randomBytes(200 << 10),
	})
}

// killedRestore is a data directory whose restore was killed mid-extraction.
func killedRestore(t *testing.T) string {
	t.Helper()
	return writeDir(t, map[string][]byte{
		".qumine/restoring":      nil,
		"world/level.dat":        levelDat(t),
		"world/region/r.9.9.mca": []byte("partial"),
	})
}

func writeDir(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for p, body := range files {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// wait returns the operation once the running backup finished.
func wait(m *Manager, id string) agentv1.BackupOperation {
	m.mu.Lock()
	done := m.done
	m.mu.Unlock()
	if done != nil {
		<-done
	}
	op, _ := m.Get(id)
	return op
}

func TestLiveBackup(t *testing.T) {
	t.Setenv("QUMINE_BACKUP_ORIGIN", "https://s3.example")
	const saved = "save-off,save-all flush,save-on"
	for _, c := range []struct {
		name                                      string
		failSave, noSaveAll, chat, old, restoring bool
		reject                                    int
		commands                                  string
		phase                                     agentv1.OperationPhase
		message                                   string
	}{
		{name: "succeeds", commands: saved, phase: agentv1.PhaseSucceeded, message: "uploaded"},
		{name: "upload refused", reject: http.StatusForbidden, commands: saved, phase: agentv1.PhaseFailed, message: "HTTP 403"},
		{name: "save failed", failSave: true, commands: saved, phase: agentv1.PhaseFailed, message: "Unable to save"},
		{name: "no save-all", noSaveAll: true, commands: saved, phase: agentv1.PhaseFailed, message: "no save-all"},
		{name: "chat is not an answer", chat: true, commands: saved, phase: agentv1.PhaseSucceeded, message: "uploaded"},
		{name: "before 1.13", old: true, commands: saved, phase: agentv1.PhaseSucceeded, message: "uploaded"},
		{name: "save failed before 1.13", old: true, failSave: true, commands: saved, phase: agentv1.PhaseFailed, message: "Saving failed: disk full"},
		// Refused before saving is touched.
		{name: "unfinished restore", restoring: true, phase: agentv1.PhaseFailed, message: "unfinished restore"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := fakes3.New(t)
			f.Reject = c.reject
			console := &fakeConsole{failSave: c.failSave, noSaveAll: c.noSaveAll, chat: c.chat, old: c.old}
			m := &Manager{DataDir: dataDir(t), Console: console, Client: f.Client()}
			console.dir = m.DataDir
			if c.restoring {
				if err := os.MkdirAll(filepath.Join(m.DataDir, ".qumine"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(m.DataDir, ".qumine/restoring"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := m.Start(t.Context(), agentv1.BackupRequest{ID: "a", Upload: upload(f, 100, agentv1.MinPartSize, 1<<30)}); err != nil {
				t.Fatal(err)
			}
			op := wait(m, "a")
			if op.Phase != c.phase || !strings.Contains(op.Message, c.message) {
				t.Fatalf("op = %+v", op)
			}
			commands, saveOff := console.state()
			if commands != c.commands || saveOff {
				t.Errorf("commands %s, saving off afterwards = %v", commands, saveOff)
			}
			switch {
			case c.failSave || c.noSaveAll:
				if f.PutCount() != 0 {
					t.Error("archived a world that was not saved")
				}
			case op.Phase == agentv1.PhaseSucceeded:
				obj := f.Object(t)
				sum := sha256.Sum256(obj)
				if op.SHA256 != hex.EncodeToString(sum[:]) || op.SizeBytes != int64(len(obj)) || op.Parts != len(f.Parts()) {
					t.Errorf("op = %+v, object %d bytes", op, len(obj))
				}
			}
		})
	}
}

// Paper 1.7.10 and Forge 1.8 answer save-all before the chunks are on disk, and
// "save-all flush" never.
func TestSavePauseWaitsForQueuedChunks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := dataDir(t)
		con := &fakeConsole{bukkit: true}
		m := &Manager{DataDir: dir, Console: con, NoFlush: true}
		start := time.Now()
		go func() {
			for size := range int64(20) {
				time.Sleep(time.Second)
				if err := os.Truncate(filepath.Join(dir, "world/region/r.0.0.mca"), size); err != nil {
					t.Error(err)
				}
			}
		}()
		if _, err := m.Pause(t.Context(), agentv1.PauseRequest{ID: "a", MaxSeconds: 60}); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took < 20*time.Second+quietWrites || took > 21*time.Second+quietWrites {
			t.Errorf("paused after %s, want once the last chunk was written", took)
		}
		if _, err := m.Resume(t.Context(), "a"); err != nil {
			t.Fatal(err)
		}
		if commands, off := con.state(); commands != "save-off,save-all,save-on" || off {
			t.Errorf("commands %s, saving off = %v", commands, off)
		}
	})
}

func TestLiveBackupDeadline(t *testing.T) {
	t.Setenv("QUMINE_BACKUP_ORIGIN", "https://s3.example")
	synctest.Test(t, func(t *testing.T) {
		for _, alreadyOff := range []bool{false, true} {
			con := &fakeConsole{saveOff: alreadyOff}
			var pauses []time.Duration
			m := &Manager{DataDir: dataDir(t), Console: con, LiveTimeout: 30 * time.Second,
				OnSavePause: func(d time.Duration) { pauses = append(pauses, d) }}
			con.dir = m.DataDir
			var stalled bool
			m.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				stalled = true
				if commands, off := con.state(); !off || commands != "save-off,save-all flush" {
					t.Errorf("saving resumed before upload returned: %s", commands)
				}
				return nil, r.Context().Err()
			})}
			up := agentv1.Upload{PartURLs: []string{"https://s3.example/a?partNumber=1"}, PartSize: agentv1.MinPartSize, MaxBytes: 1 << 30}
			start := time.Now()
			if _, err := m.Start(t.Context(), agentv1.BackupRequest{ID: "a", Upload: up}); err != nil {
				t.Fatal(err)
			}
			op := wait(m, "a")
			if !stalled || time.Since(start) != m.LiveTimeout || op.Phase != agentv1.PhaseFailed || !strings.Contains(op.Message, "live backup timed out") || m.Running() {
				t.Fatalf("after %s: %+v", time.Since(start), op)
			}
			want := "save-off,save-all flush"
			if !alreadyOff {
				want += ",save-on"
			}
			if commands, off := con.state(); commands != want || off != alreadyOff {
				t.Errorf("commands %s, saving off %t", commands, off)
			}
			if alreadyOff && len(pauses) != 0 || !alreadyOff && (len(pauses) != 1 || pauses[0] != m.LiveTimeout) {
				t.Errorf("already off %t: pauses %v", alreadyOff, pauses)
			}
		}
	})
}

func TestBackupConflictAndRepeat(t *testing.T) {
	t.Setenv("QUMINE_BACKUP_ORIGIN", "https://s3.example")
	// In a bubble, a pause that ignores the slot fails as a deadlock instead
	// of hanging on the held flush.
	synctest.Test(t, func(t *testing.T) {
		f := fakes3.New(t)
		console := &fakeConsole{gate: make(chan struct{})}
		m := &Manager{DataDir: dataDir(t), Console: console, Client: f.Client()}
		console.dir = m.DataDir
		req := agentv1.BackupRequest{ID: "a", Upload: upload(f, 100, agentv1.MinPartSize, 1<<30)}
		if _, err := m.Start(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Start(t.Context(), agentv1.BackupRequest{ID: "b", Upload: req.Upload}); !errors.Is(err, ErrConflict) {
			t.Fatalf("second backup: %v", err)
		}
		pause := agentv1.PauseRequest{ID: "p", MaxSeconds: 60}
		if _, err := m.Pause(t.Context(), pause); !errors.Is(err, ErrConflict) {
			t.Fatalf("pause during a backup: %v", err)
		}
		close(console.gate)
		op := wait(m, "a")
		again, err := m.Start(t.Context(), req)
		if err != nil || again.Phase != agentv1.PhaseSucceeded || again.SHA256 != op.SHA256 {
			t.Errorf("repeat = %+v %v", again, err)
		}
		if commands, _ := console.state(); commands != "save-off,save-all flush,save-on" {
			t.Errorf("a repeated request started another backup: %s", commands)
		}
		if _, err := m.Pause(t.Context(), pause); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Pause(t.Context(), agentv1.PauseRequest{ID: "q", MaxSeconds: 60}); !errors.Is(err, ErrConflict) {
			t.Errorf("pause during a pause: %v", err)
		}
		if _, err := m.Start(t.Context(), agentv1.BackupRequest{ID: "c", Upload: req.Upload}); !errors.Is(err, ErrConflict) {
			t.Errorf("backup during a pause: %v", err)
		}
		if _, err := m.Resume(t.Context(), pause.ID); err != nil {
			t.Fatal(err)
		}
	})
}

// A pause keeps saving off until it is resumed or its deadline passes,
// whichever comes first, and saving that was off before stays off. A
// repeated pause keeps the first one's deadline.
func TestSavePause(t *testing.T) {
	m := &Manager{}
	for _, s := range []int{0, agentv1.MaxPauseSeconds + 1} {
		if _, err := m.Pause(t.Context(), agentv1.PauseRequest{ID: "p", MaxSeconds: s}); !errors.Is(err, ErrInvalid) {
			t.Errorf("maxSeconds %d: %v", s, err)
		}
	}
	const saved = "save-off,save-all flush,save-on"
	for _, c := range []struct {
		name               string
		saveOff, noSaveAll bool
		repeat             bool          // the pause is asked for again, for longer than a new one may ask
		wait               time.Duration // before the resume
		repeatEnding       bool          // asked for again after the wait, before save-on is answered
		err                string
		alreadyOff         bool
		offBeforeResume    bool
		expired            bool
		commands           string
	}{
		{name: "resumed", offBeforeResume: true, commands: saved},
		{name: "past its deadline", wait: 61 * time.Second, expired: true, commands: saved},
		{name: "the same ID twice", repeat: true, wait: 61 * time.Second, expired: true, commands: saved},
		{name: "the same ID while saving resumes", repeatEnding: true, wait: 61 * time.Second, offBeforeResume: true, expired: true,
			commands: saved + ",save-on"},
		{name: "saving was off", saveOff: true, alreadyOff: true, offBeforeResume: true, commands: "save-off,save-all flush"},
		{name: "saving was off past the deadline", saveOff: true, wait: 61 * time.Second, alreadyOff: true, offBeforeResume: true,
			expired: true, commands: "save-off,save-all flush"},
		{name: "no save-all", noSaveAll: true, repeat: true, err: "no save-all", expired: true, commands: saved},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				console := &fakeConsole{saveOff: c.saveOff, noSaveAll: c.noSaveAll}
				if c.repeatEnding {
					console.silentSaveOns = 1
				}
				m := &Manager{DataDir: dataDir(t), Console: console}
				console.dir = m.DataDir
				req := agentv1.PauseRequest{ID: "p", MaxSeconds: 60}
				res, err := m.Pause(t.Context(), req)
				if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) || c.err == "" && err != nil {
					t.Fatalf("pause: %v, want %q", err, c.err)
				}
				if res.AlreadyOff != c.alreadyOff {
					t.Errorf("alreadyOff = %v", res.AlreadyOff)
				}
				if c.repeat {
					req.MaxSeconds = agentv1.MaxPauseSeconds + 1
					if again, rerr := m.Pause(t.Context(), req); again != res || !errors.Is(rerr, err) {
						t.Errorf("repeat = %+v %v, want %+v %v", again, rerr, res, err)
					}
				}
				time.Sleep(c.wait)
				synctest.Wait()
				if c.repeatEnding {
					if _, err := m.Pause(t.Context(), req); !errors.Is(err, ErrConflict) {
						t.Errorf("repeat after save-on was sent: %v, want a conflict", err)
					}
				}
				if commands, saveOff := console.state(); saveOff != c.offBeforeResume {
					t.Errorf("saving off before the resume = %v; commands %s", saveOff, commands)
				}
				resumed, err := m.Resume(t.Context(), req.ID)
				if err != nil || resumed.Expired != c.expired {
					t.Errorf("resume = %+v %v", resumed, err)
				}
				if again, err := m.Resume(t.Context(), req.ID); err != nil || again != resumed {
					t.Errorf("retried resume = %+v %v, want %+v", again, err, resumed)
				}
				if _, err := m.Pause(t.Context(), req); !errors.Is(err, ErrConflict) {
					t.Errorf("repeat after the resume: %v, want a conflict", err)
				}
				if commands, saveOff := console.state(); commands != c.commands || saveOff != c.saveOff {
					t.Errorf("commands %s, saving off afterwards = %v", commands, saveOff)
				}
			})
		})
	}
	// A resume during a stalled flush ends it at once and turns saving back on.
	t.Run("resumed during the flush", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			console := &fakeConsole{hold: "save-all flush", held: make(chan struct{})}
			m := &Manager{DataDir: dataDir(t), Console: console}
			console.dir = m.DataDir
			paused := make(chan error, 1)
			go func() {
				_, err := m.Pause(t.Context(), agentv1.PauseRequest{ID: "p", MaxSeconds: 60})
				paused <- err
			}()
			<-console.held
			if m.CloseIfIdleSince(time.Now()) {
				t.Fatal("shutdown admitted during save pause")
			}
			start := time.Now()
			if res, err := m.Resume(t.Context(), "p"); err != nil || !res.Expired {
				t.Errorf("resume = %+v %v, want expired", res, err)
			}
			if d := time.Since(start); d != 0 {
				t.Errorf("the resume waited %s for the flush", d)
			}
			if m.CloseIfIdleSince(start.Add(-time.Second)) {
				t.Fatal("shutdown counted a recent save pause as idle")
			}
			// The agent answers the pause 500, "context canceled".
			if err := <-paused; !errors.Is(err, context.Canceled) ||
				errors.Is(err, ErrInvalid) || errors.Is(err, ErrConflict) || errors.Is(err, ErrNotRunning) {
				t.Errorf("pause = %v, want context.Canceled and none of the errors answered 400 or 409", err)
			}
			if _, err := m.Pause(t.Context(), agentv1.PauseRequest{ID: "p", MaxSeconds: 60}); !errors.Is(err, ErrConflict) {
				t.Errorf("repeat after the resume: %v, want a conflict", err)
			}
			if commands, saveOff := console.state(); commands != saved || saveOff {
				t.Errorf("commands %s, saving off afterwards = %v", commands, saveOff)
			}
		})
	})
	// An agent that restarted knows no pause: whatever it held ended.
	t.Run("an ID that is not paused", func(t *testing.T) {
		console := &fakeConsole{}
		m := &Manager{DataDir: dataDir(t), Console: console}
		console.dir = m.DataDir
		if res, err := m.Resume(t.Context(), "p"); err != nil || !res.Expired {
			t.Errorf("resume = %+v %v", res, err)
		}
		if commands, _ := console.state(); commands != "" {
			t.Errorf("commands %s", commands)
		}
	})
}

func TestShutdownTurnsSavingBackOn(t *testing.T) {
	t.Setenv("QUMINE_BACKUP_ORIGIN", "https://s3.example")
	// Cancelled while waiting for an answer: saving is off on the server
	// either way, so save-on must be sent before Shutdown returns.
	for _, hold := range []string{"save-off", "save-all flush"} {
		t.Run(hold, func(t *testing.T) {
			f := fakes3.New(t)
			console := &fakeConsole{hold: hold, held: make(chan struct{})}
			m := &Manager{DataDir: dataDir(t), Console: console, Client: f.Client()}
			console.dir = m.DataDir
			if _, err := m.Start(t.Context(), agentv1.BackupRequest{ID: "a", Upload: upload(f, 100, agentv1.MinPartSize, 1<<30)}); err != nil {
				t.Fatal(err)
			}
			<-console.held
			if err := m.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if commands, saveOff := console.state(); saveOff {
				t.Fatalf("saving still off after Shutdown returned; commands %s", commands)
			}
			if op, _ := m.Get("a"); op.Phase != agentv1.PhaseFailed {
				t.Errorf("op = %+v", op)
			}
		})
	}
	t.Run("a pause", func(t *testing.T) {
		console := &fakeConsole{}
		m := &Manager{DataDir: dataDir(t), Console: console}
		console.dir = m.DataDir
		if _, err := m.Pause(t.Context(), agentv1.PauseRequest{ID: "p", MaxSeconds: 60}); err != nil {
			t.Fatal(err)
		}
		if err := m.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if commands, saveOff := console.state(); saveOff {
			t.Fatalf("saving still off after Shutdown returned; commands %s", commands)
		}
		if res, err := m.Resume(t.Context(), "p"); err != nil || !res.Expired {
			t.Errorf("resume after the shutdown = %+v %v, want expired", res, err)
		}
		if _, err := m.Pause(t.Context(), agentv1.PauseRequest{ID: "q", MaxSeconds: 60}); !errors.Is(err, ErrNotRunning) {
			t.Errorf("pause during shutdown: %v", err)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Shutdown returns only once a cancelled backup stopped reading the data
// directory and writing its upload, also past its deadline when a step
// does not see the cancellation, like a read blocked in the kernel.
func TestShutdownWaitsForTheArchive(t *testing.T) {
	t.Setenv("QUMINE_BACKUP_ORIGIN", "https://s3.example")
	synctest.Test(t, func(t *testing.T) {
		putting, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			once.Do(func() { close(putting); <-release })
			return nil, errors.New("connection reset")
		})}
		dir := dataDir(t)
		m := &Manager{DataDir: dir, Console: &fakeConsole{dir: dir}, Client: client}
		up := agentv1.Upload{PartURLs: []string{"https://s3.example/a?partNumber=1"}, PartSize: agentv1.MinPartSize, MaxBytes: 1 << 30}
		if _, err := m.Start(t.Context(), agentv1.BackupRequest{ID: "a", Upload: up}); err != nil {
			t.Fatal(err)
		}
		<-putting
		shut := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			shut <- m.Shutdown(ctx)
		}()
		time.Sleep(2 * time.Minute)
		select {
		case err := <-shut:
			t.Errorf("Shutdown returned while the backup still uploaded: %v", err)
			shut <- err
		default:
		}
		close(release)
		if err := <-shut; err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		// Shutdown returns once archiving stopped; the backup records its
		// failure just after.
		synctest.Wait()
		if op, _ := m.Get("a"); op.Phase != agentv1.PhaseFailed {
			t.Errorf("op = %+v", op)
		}
	})
}

func TestSaveOnUntilConfirmed(t *testing.T) {
	t.Setenv("QUMINE_BACKUP_ORIGIN", "https://s3.example")
	synctest.Test(t, func(t *testing.T) {
		f := fakes3.New(t)
		req := agentv1.BackupRequest{ID: "a", Upload: upload(f, 100, agentv1.MinPartSize, 1<<30)}
		for name, console := range map[string]*fakeConsole{
			"write errors":        {saveOnFailures: 3},
			"silent first answer": {silentSaveOns: 1},
		} {
			m := &Manager{DataDir: dataDir(t), Console: console, Client: f.Client()}
			console.dir = m.DataDir
			if _, err := m.Start(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if op := wait(m, "a"); op.Phase != agentv1.PhaseSucceeded {
				t.Fatalf("%s: op = %+v", name, op)
			}
			if commands, saveOff := console.state(); saveOff {
				t.Errorf("%s: save-on not retried; commands %s", name, commands)
			}
		}

		// Never confirmed: the backup fails, and so does the shutdown,
		// which still returns.
		console := &fakeConsole{saveOnFailures: math.MaxInt}
		m := &Manager{DataDir: dataDir(t), Console: console, Client: f.Client()}
		console.dir = m.DataDir
		if _, err := m.Start(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if op := wait(m, "a"); op.Phase != agentv1.PhaseFailed || !strings.Contains(op.Message, "save-on") {
			t.Fatalf("op = %+v", op)
		}
		// Saving is off because of the agent, not someone's choice: the
		// next backup turns it back on.
		console.mu.Lock()
		console.saveOnFailures = 0
		console.mu.Unlock()
		req.ID = "b"
		if _, err := m.Start(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if op := wait(m, "b"); op.Phase != agentv1.PhaseSucceeded {
			t.Fatalf("op = %+v", op)
		}
		if commands, saveOff := console.state(); saveOff {
			t.Errorf("saving left off; commands %s", commands)
		}
		if err := m.Shutdown(t.Context()); err != nil {
			t.Errorf("shutdown after saving was confirmed: %v", err)
		}
	})
}

func TestShutdownReportsSavingLeftOff(t *testing.T) {
	t.Setenv("QUMINE_BACKUP_ORIGIN", "https://s3.example")
	synctest.Test(t, func(t *testing.T) {
		f := fakes3.New(t)
		console := &fakeConsole{hold: "save-all flush", held: make(chan struct{}), saveOnFailures: math.MaxInt}
		m := &Manager{DataDir: dataDir(t), Console: console, Client: f.Client()}
		console.dir = m.DataDir
		if _, err := m.Start(t.Context(), agentv1.BackupRequest{ID: "a", Upload: upload(f, 100, agentv1.MinPartSize, 1<<30)}); err != nil {
			t.Fatal(err)
		}
		<-console.held
		// A caller can time out while save-on still retries. The next
		// caller must get the actual failure once those retries finish.
		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := m.Shutdown(short); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown while retrying save-on: %v", err)
		}
		if err := m.Shutdown(t.Context()); err == nil || !strings.Contains(err.Error(), "save-on") {
			t.Errorf("shutdown err = %v", err)
		}
	})
}

func TestNoBackupAfterShutdown(t *testing.T) {
	t.Setenv("QUMINE_BACKUP_ORIGIN", "https://s3.example")
	f := fakes3.New(t)
	dir := dataDir(t)
	m := &Manager{DataDir: dir, Console: &fakeConsole{dir: dir}, Client: f.Client()}
	if err := m.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(t.Context(), agentv1.BackupRequest{ID: "a", Upload: upload(f, 100, agentv1.MinPartSize, 1<<30)}); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("backup during shutdown: %v", err)
	}
}

// TestBackupThenRestore archives a data directory through the fake S3,
// serves the object and restores it into an empty directory.
func TestBackupThenRestore(t *testing.T) {
	f := fakes3.New(t)
	src := dataDir(t)
	op, err := ArchiveAndUpload(t.Context(), src, f.Client(), "",
		agentv1.BackupRequest{ID: "x", Upload: upload(f, 100, testPart, 1<<30)}, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatal(err)
	}
	archiveBytes := f.Object(t)
	gap := t.TempDir()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("X-Amz-Signature") != "s" {
			http.Error(w, "denied: "+r.URL.RawQuery, http.StatusForbidden)
			return
		}
		if r.URL.Query().Has("gap") {
			if err := os.WriteFile(filepath.Join(gap, "notes.txt"), []byte("keep me"), 0o644); err != nil {
				t.Error(err)
			}
		}
		_, _ = w.Write(archiveBytes)
	}))
	dl := &fetch.Downloader{Client: srv.Client()}

	dst := t.TempDir()
	if err := os.Mkdir(filepath.Join(dst, "lost+found"), 0o700); err != nil { // a fresh ext4 volume
		t.Fatal(err)
	}
	req := agentv1.RestoreRequest{URL: "https://store.example/archive?X-Amz-Signature=s", Checksum: "sha256:" + op.SHA256, MaxBytes: 1 << 30}
	res, err := Restore(t.Context(), openDir(t, dst), req, dl, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.World.SoftwareType != "Vanilla" || res.World.DataVersion != 5023 {
		t.Errorf("world = %+v", res.World)
	}
	for _, p := range []string{"server.properties", "world/level.dat", "world/region/r.0.0.mca"} {
		a, _ := os.ReadFile(filepath.Join(src, p))
		b, err := os.ReadFile(filepath.Join(dst, p))
		if err != nil || !bytes.Equal(a, b) {
			t.Errorf("%s differs: %v", p, err)
		}
	}
	for _, p := range []string{datadir.Tmp, ".qumine/restoring"} {
		if _, err := os.Stat(filepath.Join(dst, p)); err == nil {
			t.Errorf("%s left behind", p)
		}
	}

	if _, err := Restore(t.Context(), openDir(t, dst), req, dl, nil); !errors.Is(err, errNotEmpty) {
		t.Errorf("restore into a non-empty dir: %v", err)
	}
	// A write while the archive downloads is seen under the lock the
	// extraction holds.
	written := req
	written.URL += "&gap"
	if _, err := Restore(t.Context(), openDir(t, gap), written, dl, nil); !errors.Is(err, errNotEmpty) {
		t.Errorf("restore into a dir written during the download: %v", err)
	}
	if _, err := os.Stat(filepath.Join(gap, "server.properties")); err == nil {
		t.Error("extracted into a dir written during the download")
	}
	// A restore killed mid-extraction left its sentinel and part of the
	// world: the next restore clears them and extracts everything.
	killed := killedRestore(t)
	if _, err := Restore(t.Context(), openDir(t, killed), req, dl, nil); err != nil {
		t.Fatalf("restore after a killed restore: %v", err)
	}
	for _, p := range []string{"server.properties", "world/region/r.0.0.mca"} {
		a, _ := os.ReadFile(filepath.Join(src, p))
		if b, err := os.ReadFile(filepath.Join(killed, p)); err != nil || !bytes.Equal(a, b) {
			t.Errorf("%s differs after a killed restore: %v", p, err)
		}
	}
	for _, p := range []string{"world/region/r.9.9.mca", ".qumine/restoring"} {
		if _, err := os.Stat(filepath.Join(killed, p)); err == nil {
			t.Errorf("%s left behind by the killed restore", p)
		}
	}
	mismatch := req
	mismatch.Checksum = "sha256:" + strings.Repeat("0", 64)
	dst2 := t.TempDir()
	if _, err := Restore(t.Context(), openDir(t, dst2), mismatch, dl, nil); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Errorf("mismatch: %v", err)
	}
	if err := CheckEmpty(dst2); err != nil {
		t.Errorf("extracted despite a mismatch: %v", err)
	}
	small := req
	small.MaxBytes = int64(len(archiveBytes)) - 1
	if _, err := Restore(t.Context(), openDir(t, t.TempDir()), small, dl, nil); !errors.Is(err, fetch.ErrTooLarge) {
		t.Errorf("max bytes: %v", err)
	}
	// The error keeps the status, not the body echoing the signed URL.
	denied := req
	denied.URL = "https://store.example/archive?X-Amz-Signature=leaked"
	if _, err := Restore(t.Context(), openDir(t, t.TempDir()), denied, dl, nil); err == nil || !strings.Contains(err.Error(), "HTTP 403") || strings.Contains(err.Error(), "leaked") {
		t.Errorf("denied: %v", err)
	}
	insecure := req
	insecure.URL = strings.Replace(req.URL, "https:", "http:", 1)
	if _, err := Restore(t.Context(), openDir(t, t.TempDir()), insecure, dl, nil); err == nil {
		t.Error("http URL accepted")
	}
}

func TestRestoreFailureLeavesDirEmpty(t *testing.T) {
	type file struct {
		hdr  tar.Header
		body []byte
	}
	reg := func(name string, body []byte) file {
		return file{tar.Header{Name: name, Size: int64(len(body)), Mode: 0o644}, body}
	}
	for _, c := range []struct {
		name  string
		files []file
		want  string
	}{
		{"unsafe link", []file{reg("server.properties", []byte("x")),
			{hdr: tar.Header{Name: "evil", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}}}, "unsafe"},
		// Zeroed by a crash; extraction succeeds, inspection fails.
		{"zeroed level.dat", []file{reg("server.properties", []byte("x")), reg("world/level.dat", make([]byte, 16))}, "level.dat"},
		// The server would start "world", not the active world.
		{"two worlds", []file{reg("server.properties", []byte("level-name=survival\n")),
			reg("survival/level.dat", levelDat(t)), reg("world/level.dat", levelDat(t))}, `"world"`},
		{"nested world", []file{reg("server.properties", []byte("level-name=worlds/survival\n")),
			reg("worlds/survival/level.dat", levelDat(t)), reg("world/level.dat", levelDat(t))}, `"worlds/survival"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			zw, _ := zstd.NewWriter(&buf)
			tw := tar.NewWriter(zw)
			for _, f := range c.files {
				if err := tw.WriteHeader(&f.hdr); err != nil {
					t.Fatal(err)
				}
				if _, err := tw.Write(f.body); err != nil {
					t.Fatal(err)
				}
			}
			tw.Close()
			zw.Close()
			data := buf.Bytes()
			sum := sha256.Sum256(data)
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
			dst := t.TempDir()
			_, err := Restore(t.Context(), openDir(t, dst), agentv1.RestoreRequest{URL: "https://store.example/a", Checksum: "sha256:" + hex.EncodeToString(sum[:]), MaxBytes: 1 << 20},
				&fetch.Downloader{Client: srv.Client()}, nil)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v", err)
			}
			if entries, _ := os.ReadDir(dst); len(entries) != 0 {
				t.Errorf("left behind: %v", entries)
			}
		})
	}
}

func TestRestoreRequiresRealStateDirectories(t *testing.T) {
	for _, name := range []string{datadir.StateDir, datadir.Tmp} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("other", filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		if err := ClearInterrupted(dir, slog.New(slog.DiscardHandler)); err == nil {
			t.Errorf("accepted a link at %s", name)
		}
	}
}

// TestInterruptedClearKeepsTheSentinel: a clear that fails part-way leaves
// the sentinel, so the next start clears again instead of booting the rest.
func TestInterruptedClearKeepsTheSentinel(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := killedRestore(t)
	region := filepath.Join(dir, "world", "region")
	if err := os.Chmod(region, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(region, 0o755) })
	log := slog.New(slog.DiscardHandler)

	if err := ClearInterrupted(dir, log); err == nil {
		t.Fatal("clearing an undeletable file succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, ".qumine", "restoring")); err != nil {
		t.Fatalf("sentinel removed although the clear failed: %v", err)
	}
	if err := os.Chmod(region, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ClearInterrupted(dir, log); err != nil {
		t.Fatal(err)
	}
	if err := CheckEmpty(dir); err != nil {
		t.Errorf("not empty after the retried clear: %v", err)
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

func TestUploadDestinationPolicy(t *testing.T) {
	const signed = "https://storage.example/backup%2B1?partNumber=1&X-Amz-Signature=secret"
	if dest, err := uploadDestination(signed, ""); err != nil || dest.String() != signed {
		t.Fatal("public presigned URL changed")
	}
	for _, raw := range []string{"http://storage.example/part", "https://storage.example:8080/part", "https://user@storage.example/part", "https://storage.example/part#fragment", "https://127.0.0.1/part", "https://[::ffff:10.0.0.1]/part"} {
		if _, err := uploadDestination(raw, ""); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	// A DNS name may resolve to a private address after request validation.
	resp, err := publicUploadClient().Get("https://127.0.0.1/")
	if err == nil {
		resp.Body.Close()
		t.Fatal("loopback dial succeeded")
	}
	if !strings.Contains(err.Error(), "private upload destination") {
		t.Fatalf("expected the dialer to reject loopback, got %v", err)
	}
	if _, err := uploadDestination("http://store.test:9000/part", "http://store.test:9000"); err != nil {
		t.Fatal(err)
	}
	if _, err := uploadDestination(signed, "http://store.test:9000"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("origin restriction or URL redaction failed")
	}
}

func TestLargePartRequiresSpooling(t *testing.T) {
	// Older releases left their file behind when they were killed.
	spool := t.TempDir()
	for name, age := range map[string]time.Duration{"backup-part-1": 25 * time.Hour, "backup-part-2": 0, "download": 25 * time.Hour} {
		p := filepath.Join(spool, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, time.Time{}, time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	up := agentv1.Upload{PartURLs: []string{"https://store.example/part"}, PartSize: agentv1.MaxPartSize, MaxBytes: 1 << 30}
	u, err := newUploader(t.Context(), nil, "https://s3.example", up, spool, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Abort()
	if _, ok := u.part.(*fileBuffer); !ok {
		t.Fatal("large part did not spool")
	}
	// The new file has no name, so a kill cannot leave it behind.
	var names []string
	entries, err := os.ReadDir(spool)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if err != nil || !slices.Equal(names, []string{"backup-part-2", "download"}) {
		t.Errorf("spool directory = %q %v", names, err)
	}
}

func TestLiveBackupRequiresPinnedOrigin(t *testing.T) {
	const origin = "https://store.example"
	const target = "/bucket/object%2B1?partNumber=1&uploadId=a%2Fb&X-Amz-Signature=signed"
	req := agentv1.BackupRequest{ID: "check", Upload: agentv1.Upload{PartURLs: []string{origin + target}, PartSize: agentv1.MinPartSize, MaxBytes: 1 << 30}}
	t.Setenv("QUMINE_BACKUP_ORIGIN", "")
	// No console is attached. Rejection must precede any save operation.
	if _, err := new(Manager).Start(t.Context(), req); !errors.Is(err, ErrInvalid) {
		t.Fatalf("without a pin: %v", err)
	}
	var calls int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodPut || r.URL.Scheme != "https" || r.Host != "store.example" || r.URL.RequestURI() != target {
			t.Error("changed authority or signed request target")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	u, err := newUploader(t.Context(), client, origin, req.Upload, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Close(); err != nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestProjectedBackupOrigin(t *testing.T) {
	t.Setenv("QUMINE_BACKUP_ORIGIN", "")
	m := &Manager{OriginFile: filepath.Join(t.TempDir(), "backup-origin")}
	req := agentv1.BackupRequest{ID: "current", Upload: agentv1.Upload{
		PartURLs: []string{"https://bucket.example:9443/key?partNumber=1"}, PartSize: agentv1.MinPartSize, MaxBytes: 1 << 30}}
	for _, tc := range []struct {
		pin  string
		want error
	}{
		{"", ErrConflict},
		{"old\nhttps://bucket.example:9443", ErrConflict},
		{"current\nhttps://other.example", ErrInvalid},
		// Matching the pin allows Start to reach the console readiness check.
		{"current\nhttps://bucket.example:9443", ErrNotRunning},
	} {
		if tc.pin != "" {
			if err := os.WriteFile(m.OriginFile, []byte(tc.pin), 0600); err != nil {
				t.Fatal(err)
			}
		}
		_, err := m.Start(t.Context(), req)
		if !errors.Is(err, tc.want) {
			t.Fatalf("pin %q: %v, want %v", tc.pin, err, tc.want)
		}
		// Nothing else runs, so the message must say what is missing.
		if tc.want == ErrConflict && (!strings.Contains(err.Error(), "QUMINE_BACKUP_ORIGIN") || strings.Contains(err.Error(), "another backup")) {
			t.Errorf("pin %q: %v", tc.pin, err)
		}
	}
}
