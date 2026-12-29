package agent

import (
	"cmp"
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
	"github.com/qumine/server/dist"
)

// Forge before 1.14 asks before it opens a world that would lose something,
// such as the blocks of a mod that is gone, and waits for an answer without end.
// It can ask several times in a row. The agent answers "cancel", which leaves
// the world as it is, and keeps the server from starting again until someone
// confirms exactly what was asked, or changes something.

const questionState = "forge-question.json"

// pendingQuestion is what the server waits for.
type pendingQuestion struct {
	// ID is what has to be confirmed. It covers World and Questions.
	ID string `json:"id"`
	// World identifies the world and everything that decides on the questions.
	World string `json:"world"`
	// Questions are all that were asked, in order. The last had no answer yet.
	Questions []string `json:"questions"`
}

func newQuestion(world string, questions []string) *pendingQuestion {
	// Forge lists what is missing in no fixed order.
	sorted := make([][]string, len(questions))
	for i, q := range questions {
		sorted[i] = sortedLines(q)
	}
	b, _ := json.Marshal([]any{world, sorted})
	sum := sha256.Sum256(b)
	return &pendingQuestion{ID: hex.EncodeToString(sum[:16]), World: world, Questions: questions}
}

func sortedLines(q string) []string { return slices.Sorted(strings.SplitSeq(q, "\n")) }

func (p *pendingQuestion) failure() error {
	return fail(agentv1.ReasonWorldQuestion, fmt.Errorf("%s\n%s", p.ID, p.Questions[len(p.Questions)-1]))
}

// questionWatch recognizes the questions of a server that starts, and answers
// them.
type questionWatch struct {
	con *console.Console
	log *slog.Logger
	// grace is how long the server may take to stop after "cancel".
	grace time.Duration

	mu sync.Mutex
	// approved are the questions someone confirmed, in order.
	approved []string
	asked    []string
	refused  bool
	ready    bool
	message  []string
	size     int
}

// asksQuestions reports whether the software can ask.
func asksQuestions(ri *config.RuntimeInfo) bool {
	return ri.Type == runtimev1.SoftwareForge && dist.CompareVersions(ri.Version, "1.7") >= 0 && dist.CompareVersions(ri.Version, "1.14") < 0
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
	if w.ready || w.refused {
		return false
	}
	if at := logMessage.FindStringIndex(line); at != nil {
		w.message, w.size = nil, 0
		line = line[at[1]:]
	} else if strings.HasPrefix(line, questionPrompt) && len(w.message) > 0 {
		w.ask(strings.TrimSpace(strings.Join(w.message, "\n")))
		w.message, w.size = nil, 0
		return false
	}
	if w.size += len(line) + 1; w.size <= maxQuestion {
		w.message = append(w.message, line)
	}
	return false
}

func (w *questionWatch) ask(question string) {
	w.asked = append(w.asked, question)
	// Each one is good for one answer. Forge may leave out one whose loss is
	// saved already.
	lines := sortedLines(question)
	if i := slices.IndexFunc(w.approved, func(q string) bool { return slices.Equal(sortedLines(q), lines) }); i >= 0 {
		w.approved = w.approved[i+1:]
		w.log.Info("Forge asks what was confirmed: continuing", "question", len(w.asked))
		w.answer("fml confirm")
		return
	}
	w.refused = true
	w.log.Warn("Forge asks before it opens the world: stopping without a change", "question", len(w.asked))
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

// unanswered returns what was asked if the server was stopped for it.
func (w *questionWatch) unanswered() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.refused {
		return nil
	}
	return slices.Clone(w.asked)
}

// checkQuestion returns what someone confirmed of the pending questions, or the
// failure that the server still waits. A question about another world, other
// mods or another configuration is forgotten: Forge will ask again if need be.
func checkQuestion(d *datadir.Dir, cfg *runtimev1.Config, ri *config.RuntimeInfo) ([]string, error) {
	var p pendingQuestion
	if err := d.LoadState(questionState, &p); err != nil {
		return nil, fail(agentv1.ReasonPrepareFailed, err)
	}
	if p.ID == "" {
		return nil, nil
	}
	world, err := questionWorld(d, cfg, ri)
	if err != nil {
		return nil, fail(agentv1.ReasonPrepareFailed, err)
	}
	// The ID is worked out anew, so an edited file confirms nothing.
	if len(p.Questions) == 0 || p.World != world || newQuestion(world, p.Questions).ID != p.ID {
		return nil, forgetQuestion(d)
	}
	if cfg.Server.ConfirmQuestion != p.ID {
		return nil, p.failure()
	}
	return p.Questions, nil
}

func forgetQuestion(d *datadir.Dir) error {
	return d.Update(func() error {
		if err := d.Root().Remove(path.Join(datadir.StateDir, questionState)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail(agentv1.ReasonPrepareFailed, err)
		}
		return nil
	})
}

// recordQuestion saves what the stopped server waits for, and returns it as the
// failure.
func recordQuestion(d *datadir.Dir, cfg *runtimev1.Config, ri *config.RuntimeInfo, questions []string) error {
	world, err := questionWorld(d, cfg, ri)
	if err != nil {
		return fail(agentv1.ReasonPrepareFailed, err)
	}
	p := newQuestion(world, questions)
	if err := d.Update(func() error { return d.SaveState(questionState, p) }); err != nil {
		return fail(agentv1.ReasonPrepareFailed, err)
	}
	return p.failure()
}

// questionWorld identifies the world by its level.dat, and what decides on
// Forge's questions: the software, the pack, the addons and the files under
// mods/ and config/. It is taken while the server doesn't run.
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
	level, err := d.Root().Open(path.Join(datadir.LevelName, "level.dat"))
	switch {
	case err == nil:
		_, err = io.Copy(h, level)
		level.Close()
		if err != nil {
			return "", err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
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
