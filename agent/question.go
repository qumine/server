package agent

import (
	"regexp"
	"strings"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
)

// Forge before 1.14, and mods for it, can ask in the console before a world is
// opened, for example because blocks of a mod that is gone would be removed.
// Then the server waits for an answer without end. The agent reports the
// question and never answers it: only a person knows what they can lose.

// A questionWatch finds that question in the output of a server that starts.
// Whatever prints the same text is reported too, until the game's main thread
// goes on. That is harmless, as the report is only shown.
type questionWatch struct {
	st *state
	// message is what the main thread logs now, without the lines that more
	// counts for want of room. It is nil within another thread's message.
	message []string
	size    int
	more    int
}

var (
	// logMessage starts a message of the log. The lines after it belong to it
	// until the next.
	logMessage = regexp.MustCompile(`^\[[^\]]{1,40}\] \[([^\]/]{1,80})/[A-Z]{1,8}\][^:]{0,120}: `)
	// questionPrompt is the first line after a question.
	questionPrompt = "Run the command /fml confirm or "
)

const (
	mainThread = "Server thread"
	// maxQuestion is the most bytes of a question that are reported.
	maxQuestion = 3 << 10
)

// observe reads one line of output, which stays in the log.
func (w *questionWatch) observe(line string) bool {
	switch m := logMessage.FindStringSubmatch(line); {
	case m != nil:
		w.message, w.size, w.more = nil, 0, 0
		if m[1] == mainThread {
			w.st.setQuestion(nil)
			w.message = []string{}
			w.add(line[len(m[0]):])
		}
	case w.message == nil:
	case strings.HasPrefix(line, questionPrompt):
		w.st.setQuestion(&agentv1.Question{Message: strings.TrimSpace(strings.Join(w.message, "\n")), MoreLines: w.more, AskedAt: time.Now().UTC()})
		w.message = nil
	default:
		w.add(line)
	}
	return false
}

func (w *questionWatch) add(line string) {
	if w.size += len(line) + 1; w.size <= maxQuestion && w.more == 0 {
		w.message = append(w.message, line)
	} else if strings.TrimSpace(line) != "" {
		w.more++
	}
}

func (s *state) setQuestion(q *agentv1.Question) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.question = q
}
