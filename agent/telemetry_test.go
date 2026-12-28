package agent

import (
	"slices"
	"testing"
	"time"
)

// Lag reduces completed ticks per second, but idle time is never tick work.
func TestProbeWindow(t *testing.T) {
	ticks, roster := parseTicks("80 5000000000 800000000 2 Alex .Sam")
	if ticks == nil || ticks.TPS != 16 || ticks.MSPT == nil || *ticks.MSPT != 10 || roster == nil || !roster.Complete || len(roster.Names) != 2 {
		t.Fatalf("probe: %+v, %+v", ticks, roster)
	}
	for _, msg := range []string{"0 5000000000 0", "3 5000000000 6000000000", "100 4000000000 0", "100 61000000000 0", "6000 5000000000 0", "invalid"} {
		if ticks, _ := parseTicks(msg); ticks != nil {
			t.Fatal(msg)
		}
	}
	if ticks, roster := parseTicks("100 5000000000 1000000000 1 @a"); ticks == nil || roster != nil {
		t.Fatal("unsafe player name")
	}
}

func TestNativeMeasurements(t *testing.T) {
	s := &state{bedrock: true}
	m := nativeMetrics{state: s, requested: time.Now()}
	if m.observe("Alex: Gametime is 9") || !m.observe("[2026-12-19 02:39:39:829 INFO] Gametime is 358") || s.ticks != nil {
		t.Fatal("first reading is only a baseline")
	}
	m.requested = time.Now()
	m.baseline = m.requested.Add(-5 * time.Second)
	if !m.observe("[2026-12-19 02:39:44:829 INFO] Gametime is 458") || s.ticks == nil || s.ticks.MSPT != nil || s.ticks.TPS < 19.5 || s.ticks.TPS > 20.1 {
		t.Fatalf("Bedrock: %+v", s.ticks)
	}
	for _, name := range []string{"Sam", "Kim", "Jo", "Alex", "Robin", "Max"} {
		m.observe("[2026-12-19 02:39:45:829 INFO] Player connected: " + name + ", xuid: 1")
	}
	if want := []string{"Alex", "Jo", "Kim", "Max", "Robin", "Sam"}; !slices.Equal(s.roster.Names, want) {
		t.Fatalf("roster %v, want a stable order %v", s.roster.Names, want)
	}
	// One name left out would hide the whole list, as it no longer matches
	// the player count.
	for _, name := range []string{"Good Player", "Ærø#1234", "@a", `x" y`} {
		m.observe("[2026-12-19 02:39:46:829 INFO] Player connected: " + name + ", xuid: 1")
	}
	m.observe("[2026-12-19 02:39:47:829 INFO] Player disconnected: Alex, xuid: 1, pfid: 2")
	if want := []string{"Good Player", "Jo", "Kim", "Max", "Robin", "Sam", "Ærø#1234"}; !slices.Equal(s.roster.Names, want) {
		t.Fatalf("roster %v, want %v", s.roster.Names, want)
	}
	if s.roster.XUIDs["Good Player"] != "1" || s.online["1"] == "" {
		t.Fatalf("XUIDs %v, online %v", s.roster.XUIDs, s.online)
	}
	m.requested = time.Now()
	s.bedrock = false
	if !m.observe("TPS: 20.0 MSPT: 0.24ms") || s.ticks == nil || s.ticks.MSPT == nil || *s.ticks.MSPT != 0.24 || m.observe("TPS: 20.0 MSPT: 0.24ms") {
		t.Fatal("only the requested Pumpkin reply should be consumed")
	}
}

func TestInsertProbeFlagKeepsGuardFirst(t *testing.T) {
	guard := "-javaagent:/opt/qumine/jndiguard/agent.jar"
	// With the guard present, the probe goes right after it.
	got := insertProbeFlag([]string{guard, "-Xmx1g", "-jar", "s.jar"}, "-javaagent:/opt/qumine/probe/agent.jar")
	if got[0] != guard || got[1] != "-javaagent:/opt/qumine/probe/agent.jar" {
		t.Fatalf("guard must stay first with the probe after it: %v", got)
	}
	// Without a leading guard, the probe just goes first.
	got = insertProbeFlag([]string{"-Xmx1g"}, "-javaagent:/opt/qumine/probe/agent.jar")
	if got[0] != "-javaagent:/opt/qumine/probe/agent.jar" {
		t.Fatalf("probe should be first when there is no guard: %v", got)
	}
}
