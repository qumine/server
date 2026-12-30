package agent

import (
	"bytes"
	"regexp"
	"strings"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
)

// Forge before 1.14, and mods for it, can ask in the console before a world is
// opened, for example because blocks of a mod that is gone would be removed.
// Then the server waits for an answer without end. The agent reports the
// question and never answers it: only a person knows what they can lose.

// A questionWatch finds that question in the output of a server that starts. It
// is a writer beside the log's own, so it can't hold up or change the log.
// Whatever prints exactly the same is reported too, until the game's main
// thread goes on.
type questionWatch struct {
	st *state
	// line is the start of an unfinished line, up to maxQuestionLine.
	line []byte
	// message is the warning that the main thread logs now, nil for anything
	// else, and more counts its lines that were cut or left out.
	message []string
	size    int
	more    int
	// prompted is whether the line before was questionPrompt.
	prompted bool
}

// logMessage starts a message of the log. The lines after it belong to it until
// the next.
var logMessage = regexp.MustCompile(`^\[[^\]]{1,40}\] \[([^\]/]{1,80})/([A-Z]{1,8})\][^:]{0,120}: `)

const (
	mainThread = "Server thread"
	// questionPrompt and questionHint end each question, in every Forge that
	// asks.
	questionPrompt = "Run the command /fml confirm or or /fml cancel to proceed." //nolint:dupword // Forge says it twice
	questionHint   = "Alternatively start the server with -Dfml.queryResult=confirm or -Dfml.queryResult=cancel to preselect the answer."
	// maxQuestion is the most bytes of a question that are reported.
	maxQuestion     = 3 << 10
	maxQuestionLine = 4 << 10
)

// Write reads output of the server. It never fails.
func (w *questionWatch) Write(p []byte) (int, error) {
	n := len(p)
	for {
		line, rest, ended := bytes.Cut(p, []byte("\n"))
		w.line = append(w.line, line[:min(len(line), maxQuestionLine-len(w.line))]...)
		if !ended {
			return n, nil
		}
		w.observe(strings.TrimSuffix(string(w.line), "\r"))
		w.line, p = w.line[:0], rest
	}
}

func (w *questionWatch) observe(line string) {
	prompted := w.prompted
	w.prompted = false
	switch m := logMessage.FindStringSubmatch(line); {
	case m != nil:
		w.message, w.size, w.more = nil, 0, 0
		if m[1] != mainThread {
			return
		}
		w.st.setQuestion(nil)
		if m[2] == "WARN" {
			w.message = []string{}
			w.add(line[len(m[0]):])
		}
	case w.message == nil:
	case line == questionPrompt:
		w.prompted = true
	case prompted && line == questionHint:
		w.st.setQuestion(&agentv1.Question{Message: strings.TrimSpace(strings.Join(w.message, "\n")), MoreLines: w.more, AskedAt: time.Now().UTC()})
		w.message = nil
	default:
		w.add(line)
	}
}

func (w *questionWatch) add(line string) {
	room := maxQuestion - w.size
	w.size += len(line) + 1
	switch {
	case len(line) <= room:
		w.message = append(w.message, line)
	case w.more == 0 && room > 0:
		w.message = append(w.message, strings.ToValidUTF8(line[:room], "")+"…")
		fallthrough
	default:
		if strings.TrimSpace(line) != "" {
			w.more++
		}
	}
}

func (s *state) setQuestion(q *agentv1.Question) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.question = q
}
