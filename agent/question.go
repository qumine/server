package agent

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/config"
	"github.com/qumine/server/console"
	"github.com/qumine/server/datadir"
)

// Forge before 1.14 asks before it opens a world that would lose something,
// such as the blocks of a mod that is gone, and waits for an answer without end.
// It can ask several times in a row. The agent answers "cancel", which leaves
// the world as it is, and keeps the server from starting again until someone
// confirms exactly what was asked, or changes something.
//
// A confirmation is good for one start. The question it names is removed from
// the volume before the game runs, so that a crash, a restored copy or a later
// start asks again.

// pendingQuestion is what the server waits for.
type pendingQuestion struct {
	// ID is what has to be confirmed. It is random: the same question asked
	// again, or about a copy of the world, needs a new answer.
	ID string `json:"id"`
	// World identifies the world and what decides on the questions, for changes
	// that the agent doesn't see (questionWorld).
	World string `json:"world"`
	// Questions are all that were asked, in order. The last had no answer yet.
	Questions []string `json:"questions"`
}

func sortedLines(q string) []string { return slices.Sorted(strings.SplitSeq(q, "\n")) }

// sameQuestion compares all of two questions. Forge lists what is missing in no
// fixed order.
func sameQuestion(a, b string) bool { return slices.Equal(sortedLines(a), sortedLines(b)) }

// noID stands for the ID of questions that nobody can confirm.
const noID = "-"

// questionFailure reports the questions with the ID to confirm. The termination
// message holds little, so it says how much of each was left out.
func questionFailure(id string, questions []string) error {
	var b strings.Builder
	for _, q := range questions {
		b.WriteString("\n" + shorten(q, maxQuestionText/len(questions)))
	}
	return fail(agentv1.ReasonWorldQuestion, errors.New(id+b.String()))
}

const maxQuestionText = 3000

// shorten cuts q after a line within size bytes and says how many follow.
func shorten(q string, size int) string {
	if len(q) <= size {
		return q
	}
	lines := strings.Split(q, "\n")
	n, kept := 0, 0
	for _, line := range lines {
		if n += len(line) + 1; n > size {
			break
		}
		kept++
	}
	left := 0
	for _, line := range lines[kept:] {
		if strings.TrimSpace(line) != "" {
			left++
		}
	}
	return strings.Join(append(lines[:kept:kept], fmt.Sprintf("(%d more lines)", left)), "\n")
}

// questionWatch recognizes the questions of a server that starts, and answers
// them.
type questionWatch struct {
	con *console.Console
	log *slog.Logger
	// grace is how long the server may take to stop after "cancel".
	grace time.Duration
	// edits counts the changes of the files. One since the start makes the
	// confirmation void.
	edits func() int64

	mu sync.Mutex
	// approved are the questions someone confirmed, in order, for the files as
	// they were at approvedAt.
	approved   []string
	approvedAt int64
	asked      []string
	refused    bool
	ready      bool
	message    []string
	size       int
	// partial is whether a part of message is missing.
	partial bool
	// unsure says why nobody can confirm what was asked, or is empty.
	unsure string
}

// refuseAnswer refuses a command from outside that Forge would take for the
// answer to a question, now or to one that is still to come: it looks for one
// among all the commands that wait. What counts for Forge is the command in
// lower case without the spaces around it.
func refuseAnswer(command string) error {
	words := strings.Fields(strings.ToLower(command))
	if len(words) < 2 || strings.TrimPrefix(words[0], "/") != "fml" || words[1] != "confirm" && words[1] != "cancel" {
		return nil
	}
	return errors.New("the agent answers Forge's questions: accept one with confirmQuestion")
}

// A message of the log starts with its time and thread. The lines after it
// belong to it until the next.
var logMessage = regexp.MustCompile(`^\[[^\]]{1,40}\] \[[^\]]{1,80}\][^:]{0,120}: `)

const (
	questionPrompt = "Run the command /fml confirm or "
	maxQuestion    = 256 << 10
)

// observe reads one line of output. It keeps every line in the log.
func (w *questionWatch) observe(line string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ready {
		return false
	}
	if at := logMessage.FindStringIndex(line); at != nil {
		w.message, w.size, w.partial = nil, 0, false
		line = line[at[1]:]
	} else if strings.HasPrefix(line, questionPrompt) && len(w.message) > 0 {
		w.ask(strings.TrimSpace(strings.Join(w.message, "\n")), w.partial)
		w.message, w.size, w.partial = nil, 0, false
		return false
	}
	if w.size += len(line) + 1; w.size <= maxQuestion {
		w.message = append(w.message, line)
	} else {
		w.partial = true
	}
	return false
}

// tooLong is told of a line that observe never sees.
func (w *questionWatch) tooLong() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.partial = true
}

func (w *questionWatch) ask(question string, partial bool) {
	if w.refused {
		// Forge waits for one answer at a time. Something else printed one of
		// the two, and nobody can tell which one took it.
		w.unsure = "another question followed before the server stopped"
		return
	}
	n := len(w.asked)
	w.asked = append(w.asked, question)
	if partial {
		w.unsure = "a part of the question was too long to read"
	} else if n < len(w.approved) && sameQuestion(w.approved[n], question) && w.edits() == w.approvedAt {
		w.log.Info("Forge asks what was confirmed: continuing", "question", n+1)
		w.answer("fml confirm")
		return
	}
	w.refused = true
	w.log.Warn("Forge asks before it opens the world: stopping without a change", "question", n+1)
	w.answer("fml cancel")
	go w.end()
}

// answer doesn't hold up the output that the server may be waiting to write.
func (w *questionWatch) answer(command string) {
	go func() {
		if err := w.con.Command(command); err != nil && !errors.Is(err, console.ErrNotRunning) {
			w.log.Warn("answering Forge's question", "err", err)
		}
	}()
}

// end stops a server that doesn't end after "cancel".
func (w *questionWatch) end() {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		select {
		case <-w.con.Done():
			return
		case <-time.After(w.grace):
			// Forge stops. Whatever else printed the question doesn't, and must
			// never make the agent confirm the next one that is real.
			w.mu.Lock()
			w.unsure = "the server didn't stop when it was cancelled"
			w.mu.Unlock()
			w.log.Warn("the server doesn't stop after its question was cancelled", "signal", sig)
			_ = w.con.Signal(sig)
		}
	}
}

// started ends the watch once the server accepts players.
func (w *questionWatch) started() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ready, w.message = true, nil
}

// unanswered returns what was asked if the server was stopped for it, and why
// nobody can confirm it, if so.
func (w *questionWatch) unanswered() (asked []string, unsure string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.refused {
		return nil, ""
	}
	return slices.Clone(w.asked), w.unsure
}

// takeQuestion returns what someone confirmed of the open question, which it
// uses up, or the failure that the server still waits. A question from before a
// change is forgotten: Forge will ask again if need be. edits is what the count
// of changes was then.
func takeQuestion(d *datadir.Dir, cfg *runtimev1.Config, ri *config.RuntimeInfo, now time.Time) (approved []string, edits int64, err error) {
	world, err := questionWorld(d, cfg, ri)
	if err != nil {
		return nil, 0, fail(agentv1.ReasonPrepareFailed, err)
	}
	err = d.Update(func() error {
		edits = d.Edits()
		var p pendingQuestion
		if err := d.LoadState(datadir.QuestionState, &p); err != nil {
			return fail(agentv1.ReasonPrepareFailed, err)
		}
		if p.ID == "" {
			return nil
		}
		confirmed := cfg.Server.ConfirmQuestion.Covers(p.ID, now)
		if len(p.Questions) > 0 && p.World == world && !confirmed {
			return questionFailure(p.ID, p.Questions)
		}
		// Before the game runs: whatever happens then, this answer is spent.
		if err := d.DropQuestion(); err != nil {
			return fail(agentv1.ReasonPrepareFailed, fmt.Errorf("using up the answer to a question about the world: %w", err))
		}
		if confirmed && p.World == world {
			approved = p.Questions
		}
		return nil
	})
	return approved, edits, err
}

// recordQuestion saves what the stopped server waits for, and returns it as the
// failure. One that nobody can confirm isn't saved, so the next start asks anew.
func recordQuestion(d *datadir.Dir, cfg *runtimev1.Config, ri *config.RuntimeInfo, questions []string, unsure string, log *slog.Logger) error {
	if unsure != "" {
		log.Warn("the question about the world can't be confirmed", "why", unsure)
		return questionFailure(noID, questions)
	}
	world, err := questionWorld(d, cfg, ri)
	if err != nil {
		return fail(agentv1.ReasonPrepareFailed, err)
	}
	var id [16]byte
	_, _ = rand.Read(id[:]) // never fails
	p := pendingQuestion{ID: hex.EncodeToString(id[:]), World: world, Questions: questions}
	if err := d.Update(func() error { return d.SaveState(datadir.QuestionState, p) }); err != nil {
		return fail(agentv1.ReasonPrepareFailed, err)
	}
	return questionFailure(p.ID, questions)
}

// questionWorld identifies the world by its level.dat, and what decides on
// Forge's questions: the software, the pack, the addons and the files under
// mods/ and config/ by name and size. It is taken while the server doesn't run,
// for changes past the agent: those through it end the question (Dir.Edited).
func questionWorld(d *datadir.Dir, cfg *runtimev1.Config, ri *config.RuntimeInfo) (string, error) {
	srv := cfg.Server
	type addon struct{ Name, Checksum string }
	var addons []addon
	for _, a := range srv.Addons {
		addons = append(addons, addon{a.Name, a.Checksum})
	}
	slices.SortFunc(addons, func(a, b addon) int { return cmp.Compare(a.Name, b.Name) })
	pack := ""
	var exclude []string
	if m := srv.Modpack; m != nil {
		pack, exclude = m.Checksum, slices.Sorted(slices.Values(m.Exclude))
	}
	h := sha256.New()
	enc := json.NewEncoder(h)
	if err := enc.Encode([]any{ri.Type, ri.Version, ri.LoaderVersion, addons, pack, exclude}); err != nil {
		return "", err
	}
	// The game opens either of them (world.FindSave).
	for _, name := range []string{"level.dat", "level.dat_old"} {
		level, err := d.Root().Open(path.Join(datadir.LevelName, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, _ = io.WriteString(h, name)
		_, err = io.Copy(h, level)
		level.Close()
		if err != nil {
			return "", err
		}
	}
	for _, dir := range []string{"mods", "config"} {
		err := filepath.WalkDir(filepath.Join(d.Path, dir), func(name string, e fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil || e.IsDir() {
				return err
			}
			fi, err := e.Info()
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(d.Path, name)
			if err != nil {
				return err
			}
			return enc.Encode([]any{filepath.ToSlash(rel), fi.Size()})
		})
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
