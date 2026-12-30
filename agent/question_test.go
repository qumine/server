package agent

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	"github.com/qumine/server/config"
	"github.com/qumine/server/console"
)

const (
	asks  = "[12:00:00] [Server thread/WARN] [FML]: Forge Mod Loader detected missing blocks/items."
	info  = "[12:00:09] [Server thread/INFO] [FML]: confirmed"
	other = "[12:00:01] [Thread-7/INFO] [mod]: still downloading"
	long  = 40 << 10
)

// The report is there from the prompt until the main thread goes on, and has
// only what that thread wrote.
func TestQuestionInTheLog(t *testing.T) {
	const missing = "Forge Mod Loader detected missing blocks/items."
	for name, tc := range map[string]struct {
		lines []string
		want  string // the message, "" for no question
		more  int
	}{
		"asked":                     {[]string{asks, "", "Missing Blocks/Items:", "mod:a", "", questionPrompt, questionHint}, missing + "\n\nMissing Blocks/Items:\nmod:a", 0},
		"another thread goes on":    {[]string{asks, "mod:a", questionPrompt, questionHint, other, "a line of it", questionPrompt, questionHint}, missing + "\nmod:a", 0},
		"answered":                  {[]string{asks, "mod:a", questionPrompt, questionHint, info}, "", 0},
		"answered, a long line":     {[]string{asks, "mod:a", questionPrompt, questionHint, info + strings.Repeat("x", long)}, "", 0},
		"asked again":               {[]string{asks, "mod:a", questionPrompt, questionHint, info, asks, "mod:b", questionPrompt, questionHint}, missing + "\nmod:b", 0},
		"another thread's text":     {[]string{other, "mod:a", questionPrompt, questionHint}, "", 0},
		"only the prompt":           {[]string{questionPrompt, questionHint}, "", 0},
		"no warning":                {[]string{strings.Replace(asks, "WARN", "INFO", 1), questionPrompt, questionHint}, "", 0},
		"instructions of a mod":     {[]string{asks, "Run the command /fml confirm or see the docs.", questionHint}, "", 0},
		"not the end of a question": {[]string{asks, questionPrompt, "mod:a", questionHint}, "", 0},
		"no prompt":                 {[]string{asks, "mod:a"}, "", 0},
		"a long list": {[]string{asks, strings.Repeat("a", 1000), strings.Repeat("b", 1000), strings.Repeat("c", 1500), "", "d", questionPrompt, questionHint},
			missing + "\n" + strings.Repeat("a", 1000) + "\n" + strings.Repeat("b", 1000) + "\n" + strings.Repeat("c", 3072-48-1001-1001) + "…", 2},
		"a first line too long": {[]string{strings.Replace(asks, missing, strings.Repeat("é", long), 1), questionPrompt, questionHint}, strings.Repeat("é", 1536) + "…", 1},
	} {
		output := strings.Join(tc.lines, "\r\n") + "\n"
		for _, size := range []int{1, 1000, len(output)} { // however it arrives
			st := &state{}
			w := &questionWatch{st: st}
			for part := range slices.Chunk([]byte(output), size) {
				if n, err := w.Write(part); n != len(part) || err != nil {
					t.Fatal(n, err)
				}
			}
			switch q := st.question; {
			case (q != nil) != (tc.want != ""):
				t.Errorf("%s: %+v", name, q)
			case q != nil && (q.Message != tc.want || q.MoreLines != tc.more || q.AskedAt.IsZero()):
				t.Errorf("%s: %+v", name, q)
			}
			if cap(w.line) > 2*maxQuestionLine {
				t.Errorf("%s: keeps %d bytes", name, cap(w.line))
			}
		}
	}
}

// Once players could join, nothing that is printed is a question about the
// world, also while the server doesn't answer for a while.
func TestNoQuestionAfterReady(t *testing.T) {
	con := console.New(console.NewBuffer(10))
	if err := con.Start(console.Spec{Path: "/bin/sleep", Args: []string{"60"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = con.Signal(syscall.SIGKILL); <-con.Done() })
	st := &state{proc: con, resources: &sampler{}, question: &agentv1.Question{Message: "a"}}
	if s, _ := st.snapshotLocked(); s.State != agentv1.StateStarting || s.Question == nil {
		t.Errorf("before: %s, %+v", s.State, s.Question)
	}
	st.recordPing(time.Now(), true, 0)
	for range 3 {
		st.recordPing(time.Now(), false, 0)
	}
	if s, _ := st.snapshotLocked(); s.State != agentv1.StateStarting || s.Question != nil {
		t.Errorf("after: %s, %+v", s.State, s.Question)
	}
}

// The server waits as ever, and only a command from outside answers.
func TestQuestionInTheStatus(t *testing.T) {
	for _, command := range []string{"fml confirm", ""} {
		t.Run(command, func(t *testing.T) {
			h := newHarness(t, `{"software": {"type": "Forge", "version": "1.7.10", "loaderVersion": "10.13.4.1614"}, "game": {"maxPlayers": 7}, "jvm": {"garbageCollector": "G1", "heapPercentage": 75}, "timeZone": "UTC", "proxyProtocol": "None"}`)
			ri, _ := json.Marshal(config.RuntimeInfo{Type: "Forge", Version: "1.7.10", LoaderVersion: "10.13.4.1614", JavaMajor: 8, DataVersion: 73, ServerJar: "/opt/qumine/server.jar"})
			if err := os.WriteFile(h.opts.Paths.RuntimeInfo, ri, 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAKE_QUESTION", "Forge Mod Loader detected missing blocks/items.\n\nmod:a")
			h.start()
			h.waitOutput("still downloading")
			st := h.status()
			if st.State != "Starting" || st.Question == nil || st.Question.Message != "Forge Mod Loader detected missing blocks/items.\n\nmod:a" {
				t.Fatalf("%s, %+v", st.State, st.Question)
			}
			if strings.Contains(h.output.String(), "answered") {
				t.Fatal("the agent answered")
			}
			if command == "" {
				h.cancel() // a stop cancels it
			} else {
				if got, body := h.request(http.MethodPost, "/v1/console", map[string]string{"command": command}); got != http.StatusNoContent {
					t.Fatalf("%d %s", got, body)
				}
				h.waitReady()
				if q := h.status().Question; q != nil {
					t.Errorf("still asks %+v", q)
				}
				h.cancel()
			}
			if code := h.wait(); code != 0 {
				t.Errorf("exit code %d", code)
			}
			if command == "" && !strings.Contains(h.output.String(), "answered /stop") {
				t.Errorf("output %q", h.output.String())
			}
		})
	}
}
