package agent

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/config"
)

// Forge asks before it drops blocks from a world. Nobody may lose them without
// having confirmed exactly that, and an unanswered question starts no game.
func TestForgeQuestions(t *testing.T) {
	h := newHarness(t, `{"software": {"type": "Forge", "version": "1.7.10"}, "game": {"maxPlayers": 7}, "jvm": {"garbageCollector": "G1", "heapPercentage": 75}, "timeZone": "UTC", "proxyProtocol": "None"}`)
	ri, _ := json.Marshal(config.RuntimeInfo{Type: "Forge", Version: "1.7.10", LoaderVersion: "10.13.4.1614", JavaMajor: 8, DataVersion: 73, ServerJar: "/opt/qumine/server.jar"})
	write := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(h.opts.Paths.RuntimeInfo, string(ri))
	// A world from before data versions, called name.
	saved := func(name string) string {
		var buf bytes.Buffer
		z := gzip.NewWriter(&buf)
		_, _ = z.Write([]byte("\x0a\x00\x00\x0a\x00\x04Data\x08\x00\x09LevelName\x00" + string(rune(len(name))) + name + "\x00\x00"))
		_ = z.Close()
		return buf.String()
	}
	base := strings.Replace(string(must(os.ReadFile(h.opts.Paths.Config))), `"type":"Paper","version":"26.3"`, `"type":"Forge","version":"1.7.10","loaderVersion":"10.13.4.1614"`, 1)
	level := filepath.Join(h.dataDir, "world/level.dat")
	write(level, saved("old"))
	write(filepath.Join(h.dataDir, "mods/a.jar"), "a")
	first, second := filepath.Join(t.TempDir(), "1"), filepath.Join(t.TempDir(), "2")
	t.Setenv("FAKE_QUESTIONS", first+":"+second)
	h.opts.QuestionGrace = 100 * time.Millisecond

	// start confirms id and returns the ID of what is asked, or "" once the
	// server is ready. launched is whether it ran the game.
	start := func(name, id string, launched bool, says string) string {
		t.Helper()
		write(h.opts.Paths.Config, strings.Replace(base, `"server":{`, `"server":{"confirmQuestion":"`+id+`",`, 1))
		for _, o := range []*output{h.output, h.logs} {
			o.mu.Lock()
			o.b.Reset()
			o.mu.Unlock()
		}
		h.start()
		if says == "" {
			h.waitReady()
			h.cancel()
			if code := h.wait(); code != 0 {
				t.Fatalf("%s: exit code %d", name, code)
			}
			if _, err := os.Stat(filepath.Join(h.dataDir, ".qumine", questionState)); err == nil {
				t.Errorf("%s: the question is still there", name)
			}
			return ""
		}
		if code := h.wait(); code != 1 {
			t.Fatalf("%s: exit code %d", name, code)
		}
		if got := h.output.String() != ""; got != launched {
			t.Errorf("%s: launched the game: %t, output %q", name, got, h.output.String())
		}
		if launched && !strings.Contains(h.output.String(), "answered /fml cancel") {
			t.Errorf("%s: output %q", name, h.output.String())
		}
		msg := string(must(os.ReadFile(h.opts.Paths.Termination)))
		asked, text, _ := strings.Cut(strings.TrimPrefix(msg, "WorldQuestion: "), "\n")
		if len(asked) != 32 || !strings.HasPrefix(text, "Forge Mod Loader detected") || !strings.Contains(text, says) {
			t.Fatalf("%s: message %q", name, msg)
		}
		if b := must(os.ReadFile(level)); string(b) != saved("old") {
			t.Errorf("%s: the world changed", name)
		}
		return asked
	}

	write(first, "There are 2 missing blocks.\nmod:a\nmod:b")
	one := start("asked", "", true, "mod:a")
	if again := start("restarted", "", false, "mod:a"); again != one {
		t.Errorf("another ID for the same question: %s, %s", one, again)
	}
	start("another ID", strings.Repeat("0", 32), false, "mod:a")
	// Something changed: it is asked anew, and the old approval is void.
	write(filepath.Join(h.dataDir, "mods/b.jar"), "bb")
	changed := start("a mod was added", one, true, "mod:a")
	if changed == one {
		t.Error("the same ID with other mods")
	}
	// Forge lists the same in another order. Then it asks something new.
	write(first, "There are 2 missing blocks.\nmod:b\nmod:a")
	write(second, "There are 9 missing items.\nmod:sword")
	both := start("a second question", changed, true, "mod:sword")
	if both == changed {
		t.Error("the first approval covers the second question")
	}
	write(first, "There are 3 missing blocks.\nmod:a\nmod:b\nmod:c")
	more := start("more is missing than was confirmed", both, true, "mod:c")
	start("still waiting", both, false, "mod:c")
	// A game that ignores the answer is stopped.
	t.Setenv("FAKE_IGNORES_CANCEL", "1")
	write(filepath.Join(h.dataDir, "mods/b.jar"), "b")
	last := start("doesn't stop by itself", more, true, "mod:c")
	t.Setenv("FAKE_IGNORES_CANCEL", "")
	both = start("confirmed the first", last, true, "mod:sword")
	start("confirmed both", both, true, "")
	// The world was saved without them. An approval doesn't outlive that.
	write(level, saved("old"))
	start("asks again", both, true, "mod:c")
	// Without the question, as after a restore, nothing is in the way.
	write(level, saved("another"))
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	start("no question any more", "", true, "")
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestAsksQuestions(t *testing.T) {
	for version, want := range map[string]bool{"1.6.4": false, "1.7.10": true, "1.12.2": true, "1.14.4": false, "26.3": false} {
		if got := asksQuestions(&config.RuntimeInfo{Type: runtimev1.SoftwareForge, Version: version}); got != want {
			t.Errorf("Forge %s: %t", version, got)
		}
	}
	if asksQuestions(&config.RuntimeInfo{Type: runtimev1.SoftwarePaper, Version: "1.12.2"}) {
		t.Error("Paper asks nothing")
	}
}
