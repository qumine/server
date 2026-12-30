package agent

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/qumine/server/config"
)

const (
	asks   = "[12:00:00] [Server thread/WARN] [FML]: Forge Mod Loader detected missing blocks/items."
	prompt = "Run the command /fml confirm or or /fml cancel to proceed." //nolint:dupword // Forge says it twice
	last   = "Alternatively start the server with -Dfml.queryResult=confirm"
	other  = "[12:00:01] [Thread-7/INFO] [mod]: still downloading"
)

// The report is there from the prompt until the main thread goes on, and has
// only what that thread wrote.
func TestQuestionInTheLog(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		want  string // the message, "" for no question
		more  int
	}{
		"asked":                  {[]string{asks, "", "Missing Blocks/Items:", "mod:a", "", prompt, last}, "Forge Mod Loader detected missing blocks/items.\n\nMissing Blocks/Items:\nmod:a", 0},
		"another thread goes on": {[]string{asks, "mod:a", prompt, last, other, "a line of it", prompt}, "Forge Mod Loader detected missing blocks/items.\nmod:a", 0},
		"answered":               {[]string{asks, "mod:a", prompt, last, "[12:00:09] [Server thread/INFO] [FML]: confirmed"}, "", 0},
		"asked again":            {[]string{asks, "mod:a", prompt, last, "[12:00:09] [Server thread/INFO] [FML]: confirmed", asks, "mod:b", prompt}, "Forge Mod Loader detected missing blocks/items.\nmod:b", 0},
		"another thread's text":  {[]string{other, "mod:a", prompt}, "", 0},
		"only the prompt":        {[]string{prompt, last}, "", 0},
		"said in a message":      {[]string{"[12:00:00] [Server thread/INFO]: " + prompt}, "", 0},
		"no prompt":              {[]string{asks, "mod:a"}, "", 0},
		"a long list": {append(append([]string{asks}, strings.Split(strings.Repeat("mod:"+strings.Repeat("x", 995)+"\n", 5), "\n")...), prompt),
			"Forge Mod Loader detected missing blocks/items.\n" + strings.TrimSpace(strings.Repeat("mod:"+strings.Repeat("x", 995)+"\n", 3)), 2},
	} {
		st := &state{}
		w := &questionWatch{st: st}
		for _, line := range tc.lines {
			if w.observe(line) {
				t.Errorf("%s: %q is gone from the log", name, line)
			}
		}
		switch q := st.question; {
		case (q != nil) != (tc.want != ""):
			t.Errorf("%s: %+v", name, q)
		case q != nil && (q.Message != tc.want || q.MoreLines != tc.more || q.AskedAt.IsZero()):
			t.Errorf("%s: %+v", name, q)
		}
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
