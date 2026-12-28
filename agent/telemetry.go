package agent

import (
	"bufio"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	"github.com/qumine/server/console"
	"github.com/qumine/server/ping"
)

// A missing probe (for example, a standalone binary) never prevents a boot.
func attachProbe(spec *console.Spec, global, voice bool) *os.File {
	const jar = "/opt/qumine/probe/agent.jar"
	if _, err := os.Stat(jar); err != nil {
		return nil
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil
	}
	spec.Telemetry = w
	flag := "-javaagent:" + jar
	if global {
		flag += "=global"
	}
	if voice {
		if global {
			flag += ",voice"
		} else {
			flag += "=voice"
		}
	}
	spec.Args = insertProbeFlag(spec.Args, flag)
	return r
}

// insertProbeFlag keeps the Log4Shell guard agent first, so it installs before
// the probe, and places the probe right after it.
func insertProbeFlag(args []string, flag string) []string {
	if len(args) > 0 && strings.HasPrefix(args[0], "-javaagent:") && strings.Contains(args[0], "/jndiguard/") {
		return append([]string{args[0], flag}, args[1:]...)
	}
	return append([]string{flag}, args...)
}

var playerName = regexp.MustCompile(`^\.?[a-zA-Z0-9_]{1,16}$`)

func pingRoster(s *ping.Status) *agentv1.Roster {
	if s.Players.Online <= 0 || len(s.Players.Sample) == 0 {
		return nil
	}
	var names []string
	for _, p := range s.Players.Sample {
		if len(names) >= 256 || len(names) >= int(s.Players.Online) {
			break
		}
		if playerName.MatchString(p.Name) && p.Name != "Anonymous" {
			names = append(names, p.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return &agentv1.Roster{Names: names}
}

func (s *state) readTicks(r io.Reader) {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 8192), 40<<10)
	for scan.Scan() {
		line := scan.Text()
		if s.voice != nil && strings.HasPrefix(line, "voice ") {
			s.voice.Observe(line)
			continue
		}
		t, roster := parseTicks(line)
		if t == nil {
			continue
		}
		s.mu.Lock()
		s.ticks, s.roster = t, roster
		s.mu.Unlock()
	}
}

func parseTicks(line string) (*agentv1.Ticks, *agentv1.Roster) {
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return nil, nil
	}
	n, e1 := strconv.ParseUint(fields[0], 10, 32)
	span, e2 := strconv.ParseUint(fields[1], 10, 64)
	busy, e3 := strconv.ParseUint(fields[2], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || n == 0 || busy > span || span < 5e9 || span > 60e9 || n > span/1e6 {
		return nil, nil
	}
	mspt := float64(busy) / float64(n) / 1e6
	t := &agentv1.Ticks{At: time.Now().UTC(), TPS: float64(n) * 1e9 / float64(span), MSPT: &mspt}
	if len(fields) < 4 {
		return t, nil
	}
	count, err := strconv.Atoi(fields[3])
	if err != nil || count != len(fields)-4 || count > 256 {
		return t, nil
	}
	for _, name := range fields[4:] {
		if !playerName.MatchString(name) {
			return t, nil
		}
	}
	return t, &agentv1.Roster{Names: fields[4:], Complete: true}
}
