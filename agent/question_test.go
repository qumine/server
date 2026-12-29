package agent

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/archive"
	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
)

// A questionCase is a Forge server that asks before it opens its world.
type questionCase struct {
	*harness
	config, level, first, second string
}

func newQuestionCase(t *testing.T) *questionCase {
	c := &questionCase{harness: newHarness(t, `{"software": {"type": "Forge", "version": "1.7.10", "loaderVersion": "10.13.4.1614"}, "game": {"maxPlayers": 7}, "jvm": {"garbageCollector": "G1", "heapPercentage": 75}, "timeZone": "UTC", "proxyProtocol": "None"}`)}
	ri, _ := json.Marshal(config.RuntimeInfo{Type: "Forge", Version: "1.7.10", LoaderVersion: "10.13.4.1614", JavaMajor: 8, DataVersion: 73, ServerJar: "/opt/qumine/server.jar"})
	c.write(c.opts.Paths.RuntimeInfo, string(ri))
	c.config = strings.Replace(string(must(os.ReadFile(c.opts.Paths.Config))), `"type":"Paper","version":"26.3"`, `"type":"Forge","version":"1.7.10","loaderVersion":"10.13.4.1614"`, 1)
	c.level = filepath.Join(c.dataDir, "world/level.dat")
	c.write(c.level, oldWorld())
	c.write(filepath.Join(c.dataDir, "mods/a.jar"), "a")
	c.first, c.second = filepath.Join(t.TempDir(), "1"), filepath.Join(t.TempDir(), "2")
	t.Setenv("FAKE_QUESTIONS", c.first+":"+c.second)
	c.opts.QuestionGrace = bound
	return c
}

// oldWorld is a level.dat from before data versions.
func oldWorld() string {
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	_, _ = z.Write([]byte("\x0a\x00\x00\x0a\x00\x04Data\x08\x00\x09LevelName\x00\x03old\x00\x00"))
	_ = z.Close()
	return buf.String()
}

func (c *questionCase) write(name, body string) {
	c.t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

// confirming is the configuration that accepts id, until a time if one is given.
func (c *questionCase) confirming(id string, until ...time.Time) {
	c.t.Helper()
	cfg := c.config
	if id != "" {
		q := `{"id":"` + id + `"}`
		if len(until) > 0 {
			q = fmt.Sprintf(`{"id":%q,"until":%q}`, id, until[0].Format(time.RFC3339))
		}
		cfg = strings.Replace(cfg, `"server":{`, `"server":{"confirmQuestion":`+q+`,`, 1)
	}
	c.write(c.opts.Paths.Config, cfg)
	for _, o := range []*output{c.output, c.logs} {
		o.mu.Lock()
		o.b.Reset()
		o.mu.Unlock()
	}
}

func (c *questionCase) launched() bool { return c.output.String() != "" }

func (c *questionCase) pending() bool {
	_, err := os.Stat(filepath.Join(c.dataDir, ".qumine", datadir.QuestionState))
	return err == nil
}

// asked waits for the server to stop with a question that says says, without a
// change of the world, and returns its ID.
func (c *questionCase) asked(when string, says ...string) string {
	c.t.Helper()
	if code := c.wait(); code != 1 {
		c.t.Fatalf("%s: exit code %d", when, code)
	}
	msg := string(must(os.ReadFile(c.opts.Paths.Termination)))
	id, text, _ := strings.Cut(strings.TrimPrefix(msg, "WorldQuestion: "), "\n")
	for _, s := range append(says, "Forge Mod Loader detected") {
		if !strings.Contains(text, s) {
			c.t.Fatalf("%s: message %q, want %q", when, msg, s)
		}
	}
	// Without a question that waits, the server opens the world as ever.
	if id != noID && string(must(os.ReadFile(c.level))) != oldWorld() {
		c.t.Errorf("%s: the world changed", when)
	}
	if known := id != noID; known && len(id) != 32 || known != c.pending() {
		c.t.Fatalf("%s: ID %q, saved %t", when, id, c.pending())
	}
	return id
}

// opens waits until the server is ready, and stops it.
func (c *questionCase) opens(when string) {
	c.t.Helper()
	c.waitReady()
	c.cancel()
	if code := c.wait(); code != 0 {
		c.t.Fatalf("%s: exit code %d", when, code)
	}
	if c.pending() {
		c.t.Errorf("%s: the question is still open", when)
	}
	c.write(c.level, oldWorld())
}

const (
	twoBlocks = "There are 2 missing blocks.\nmod:a\nmod:b"
	oneItem   = "There is 1 missing item.\nmod:sword"
)

// Forge asks before it drops blocks from a world. Nobody may lose them without
// having confirmed exactly that, for one start.
func TestForgeQuestions(t *testing.T) {
	c := newQuestionCase(t)
	c.write(c.first, twoBlocks)
	c.confirming("")
	c.start()
	one := c.asked("the first time", "mod:a")
	if !strings.Contains(c.output.String(), "answered /fml cancel") {
		t.Errorf("output %q", c.output)
	}
	for when, id := range map[string]string{"a restart": "", "another ID": strings.Repeat("0", 32)} {
		c.confirming(id)
		c.start()
		if c.asked(when, "mod:a") != one || c.launched() {
			t.Errorf("%s asked anew, or ran the game", when)
		}
	}
	c.confirming(one, time.Now().Add(-time.Minute))
	c.start()
	if c.asked("a confirmation that lapsed", "mod:a") != one || c.launched() {
		t.Error("a confirmation that lapsed ran the game")
	}

	// Forge lists the same in another order, and then asks something new. The
	// next answer has to cover both, in this order.
	c.write(c.first, "There are 2 missing blocks.\nmod:b\nmod:a")
	c.write(c.second, oneItem)
	c.confirming(one, time.Now().Add(time.Minute))
	c.start()
	both := c.asked("a second question", "mod:a", "mod:sword")
	c.confirming(one)
	c.start()
	if c.asked("the first answer again", "mod:sword") != both || c.launched() {
		t.Error("the first answer covers the second question")
	}
	c.write(c.first, oneItem)
	c.write(c.second, twoBlocks)
	c.confirming(both)
	c.start()
	c.asked("the other way round", "mod:sword")
	c.write(c.first, twoBlocks)
	c.write(c.second, oneItem)
	c.confirming("")
	c.write(filepath.Join(c.dataDir, "mods/b.jar"), "past the agent")
	c.start()
	c.confirming(c.asked("a mod was added", "mod:a"))
	c.start()
	both = c.asked("both once more", "mod:sword")
	c.confirming(both)
	c.start()
	c.opens("both confirmed")

	// The same world comes back, and the answer is still in the configuration.
	c.confirming(both)
	c.start()
	if c.asked("a restored copy", "mod:a") == both {
		t.Error("the same ID twice")
	}
	c.write(c.level, oldWorld())
	if os.Remove(c.first) != nil || os.Remove(c.second) != nil {
		t.Fatal("removing the questions")
	}
	c.write(filepath.Join(c.dataDir, "mods/b.jar"), "the mod is back")
	c.confirming("")
	c.start()
	c.opens("nothing to ask anymore")
}

// An answer is spent before the game runs, whatever becomes of that start.
func TestForgeQuestionAnswerIsSpent(t *testing.T) {
	c := newQuestionCase(t)
	c.write(c.first, twoBlocks)
	c.write(c.second, oneItem)
	c.start()
	id := c.asked("the first time", "mod:a")

	t.Setenv("FAKE_CRASHES", "1")
	c.confirming(id)
	c.start()
	if code := c.wait(); code != 1 || !strings.Contains(c.output.String(), "answered /fml confirm") || c.pending() {
		t.Fatalf("exit code %d, output %q", code, c.output)
	}
	t.Setenv("FAKE_CRASHES", "")
	c.confirming(id)
	c.start()
	again := c.asked("after a crash", "mod:a")
	if again == id {
		t.Error("the answer survived a crash")
	}

	// Stopped while a question waits, nobody knows if it was real.
	t.Setenv("FAKE_IGNORES_CANCEL", "1")
	c.write(filepath.Join(c.dataDir, "mods/b.jar"), "another mod")
	c.confirming("")
	c.start()
	c.waitOutput("answered /fml cancel")
	c.cancel()
	if id := c.asked("told to stop", "mod:a"); id != noID {
		t.Errorf("can be confirmed as %s", id)
	}
	t.Setenv("FAKE_IGNORES_CANCEL", "")
	c.confirming("")
	c.start()
	again = c.asked("asked anew", "mod:a")

	// It can't be used up, so nothing is answered.
	state := filepath.Join(c.dataDir, ".qumine")
	if err := os.Chmod(state, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(state, 0o755) })
	if f, err := os.CreateTemp(state, "x"); err == nil { // as root
		f.Close()
		return
	}
	d := openDir(t, c.dataDir)
	cfg, ri, err := loadServer(&c.opts)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Server.ConfirmQuestion = &runtimev1.QuestionConfirmation{ID: again}
	if approved, _, err := takeQuestion(d, cfg, ri, time.Now()); err == nil || approved != nil {
		t.Errorf("approved %q without using the answer up: %v", approved, err)
	}
}

// Nobody can say yes for files that somebody changed since, on a stopped server
// or while the confirmed start is still loading.
func TestForgeQuestionAndChangedFiles(t *testing.T) {
	c := newQuestionCase(t)
	c.write(c.first, twoBlocks)
	c.start()
	id := c.asked("the first time", "mod:a")
	loaded := filepath.Join(t.TempDir(), "go on")
	t.Setenv("FAKE_WAIT", loaded)
	c.confirming(id)
	c.start()
	c.waitOutput("Loading")
	if code, body := c.request(http.MethodPut, "/v1/files/world/region/r.0.0.mca", "another world"); code/100 != 2 {
		t.Fatalf("PUT %d %s", code, body)
	}
	c.write(loaded, "")
	if c.asked("changed while it loads", "mod:a") == id {
		t.Error("the answer counts for other files")
	}
	if !strings.Contains(c.output.String(), "answered /fml cancel") {
		t.Errorf("output %q", c.output)
	}

	d := openDir(t, c.dataDir)
	if err := d.Update(d.Edited); err != nil || c.pending() {
		t.Errorf("a change on the stopped server leaves the question open: %v", err)
	}
}

// Only a question that Forge really waits with can be confirmed. Anything else
// could make the agent say yes to the next one, unseen.
func TestForgeQuestionThatNobodyCanConfirm(t *testing.T) {
	for name, tc := range map[string]struct{ first, second, why string }{
		"a mod prints it":                {printMarker + twoBlocks, "", "didn't stop when it was cancelled"},
		"a real one follows":             {printMarker + twoBlocks, oneItem, "another question followed"},
		"a line is too long":             {twoBlocks + "\n" + strings.Repeat("x", 40<<10), "", "too long to read"},
		"it is too long":                 {twoBlocks + strings.Repeat("\nmod:"+strings.Repeat("x", 1000), 300), "", "too long to read"},
		"and both of them are too long ": {twoBlocks + "\n" + strings.Repeat("x", 40<<10), oneItem, "too long to read"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newQuestionCase(t)
			if tc.second == "" && strings.HasPrefix(tc.first, printMarker) {
				c.opts.QuestionGrace = 100 * time.Millisecond
			}
			c.write(c.first, tc.first)
			if tc.second != "" {
				c.write(c.second, tc.second)
			}
			c.start()
			if id := c.asked(name, "mod:a"); id != noID {
				t.Errorf("can be confirmed as %s", id)
			}
			if tc.second != "" && string(must(os.ReadFile(c.level))) != oldWorld() {
				t.Error("the world changed")
			}
			if !strings.Contains(c.logs.String(), tc.why) {
				t.Errorf("the log doesn't say %q:\n%s", tc.why, c.logs)
			}
		})
	}
}

// Commands from outside never answer for Forge, also none that waits for a
// question still to come.
func TestForgeQuestionsAndTheConsole(t *testing.T) {
	c := newQuestionCase(t)
	c.write(c.first, twoBlocks)
	loading := filepath.Join(t.TempDir(), "go on")
	t.Setenv("FAKE_WAIT", loading)
	c.start()
	c.waitOutput("Loading")
	for _, command := range []string{"fml confirm", " FML  Confirm ", "fml cancel", "fml confirm now"} {
		if code, body := c.request(http.MethodPost, "/v1/console", map[string]string{"command": command}); code != http.StatusBadRequest || !strings.Contains(string(body), "confirmQuestion") {
			t.Errorf("%q: %d %s", command, code, body)
		}
	}
	if code, body := c.request(http.MethodPost, "/v1/console", map[string]string{"command": "say fml confirm"}); code != http.StatusNoContent {
		t.Errorf("another command: %d %s", code, body)
	}
	c.write(loading, "")
	c.asked("then Forge asks", "mod:a")
}

// The open question stays out of backups: a restored copy asks again.
func TestForgeQuestionIsNotBackedUp(t *testing.T) {
	c := newQuestionCase(t)
	c.write(c.first, twoBlocks)
	c.start()
	c.asked("the first time", "mod:a")
	f, err := os.Create(filepath.Join(t.TempDir(), "backup"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := archive.Create(t.Context(), c.dataDir, f); err != nil {
		t.Fatal(err)
	}
	copied := t.TempDir()
	if _, err := archive.Extract(t.Context(), f, copied, archive.Options{MaxBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(copied, "world/level.dat")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(copied, ".qumine", datadir.QuestionState)); err == nil {
		t.Error("the copy has the open question")
	}
}

func TestShortenedQuestion(t *testing.T) {
	long := "There are 4 missing blocks.\nmod:a\nmod:b\n\nmod:c\nmod:d"
	for size, want := range map[int]string{100: long, 40: "There are 4 missing blocks.\nmod:a\nmod:b\n(2 more lines)", 5: "(5 more lines)"} {
		if got := shorten(long, size); got != want {
			t.Errorf("%d bytes: %q", size, got)
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
