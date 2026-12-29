// Package jvm builds the server's Java command line. There are no
// free-form arguments, and -D properties are filtered.
package jvm

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/config"
)

type Input struct {
	JVM      runtimev1.JVM
	TimeZone string
	Runtime  *config.RuntimeInfo
	// PackMods counts the mods that a modpack installed.
	PackMods int
	// MemoryLimit is the container's limit in bytes, 0 if unknown.
	MemoryLimit int64
	// ProcessorLimit is the CPU quota rounded up, 0 for no known quota.
	ProcessorLimit int
}

// GCLog is the GC log the agent follows for the heap (gclog). /tmp
// is the container's own, not the data volume.
const GCLog = "/tmp/qumine-gc.log"

// Generational ZGC arrived in JDK 21 and became the default in JDK 23.
func zgcFlags(javaMajor int) []string {
	f := []string{"-XX:+UseZGC"}
	if javaMajor == 21 || javaMajor == 22 {
		f = append(f, "-XX:+ZGenerational")
	}
	return f
}

// heapPercentage leaves proportionally more space for native memory and the
// agent on small servers. Interpolate so fractional limits scale smoothly.
func heapPercentage(in Input) float64 {
	if !in.JVM.AdaptiveHeap || in.MemoryLimit <= 0 {
		return float64(in.JVM.HeapPercentage)
	}
	gib := float64(in.MemoryLimit) / (1 << 30)
	points := [...]struct{ limit, percent float64 }{
		{2, 65}, {3, 75}, {4, 78}, {6, 82}, {8, 85}, {12, 88}, {16, 90},
	}
	prev := points[0]
	if gib <= prev.limit {
		return prev.percent
	}
	for _, next := range points[1:] {
		if gib <= next.limit {
			return prev.percent + (next.percent-prev.percent)*(gib-prev.limit)/(next.limit-prev.limit)
		}
		prev = next
	}
	// Above 32 GiB, hold the target at 28.8 GiB until 75% of the limit is
	// larger. A constant 90% would push G1 past compressed oops earlier.
	return max(75, min(90, 90*32/gib))
}

// MaxHeap estimates the maximum heap of a Java 11 server, which doesn't log
// it, unlike later releases (gclog). It is 0 without a known memory limit.
func MaxHeap(in Input) int64 {
	if in.Runtime.JavaMajor != 11 {
		return 0
	}
	// Java 11 keeps a heap sized by a percentage below 30 GiB, for zero-based
	// compressed pointers (Arguments::set_heap_size).
	return min(int64(float64(in.MemoryLimit)*heapPercentage(in)/100), 30<<30)
}

// vmFlags uses the CPUs available to the process, including CPU affinity.
func vmFlags(in Input, cpus int) []string {
	// Java 8 requires a decimal point on percentage options.
	percentage := func(n float64) string {
		value := strconv.FormatFloat(n, 'f', -1, 64)
		if in.Runtime.JavaMajor == 8 && !strings.Contains(value, ".") {
			return value + ".0"
		}
		return value
	}
	heap := heapPercentage(in)
	args := []string{
		"-XX:MaxRAMPercentage=" + percentage(heap),
		"-XX:+DisableExplicitGC",
		// No hsperfdata in /tmp, and no shared-memory stall on writes.
		"-XX:+PerfDisableSharedMem",
		"-XX:+ExitOnOutOfMemoryError",
	}
	// Initially request up to half the memory limit, capped at 1 GiB.
	// A percentage respects a tighter memory limit detected by HotSpot.
	// Leave initial sizing to the VM when the container has no known limit.
	if in.MemoryLimit > 0 {
		initial := min(heap, 50, 100.0*(1<<30)/float64(in.MemoryLimit))
		args = append(args, "-XX:InitialRAMPercentage="+percentage(initial))
	}
	if in.ProcessorLimit > 0 {
		args = append(args, fmt.Sprintf("-XX:ActiveProcessorCount=%d", min(cpus, in.ProcessorLimit)))
	}
	if in.JVM.GarbageCollector == runtimev1.GarbageCollectorZGC {
		args = append(args, zgcFlags(in.Runtime.JavaMajor)...)
	} else {
		args = append(args, "-XX:+UseG1GC")
	}
	if in.Runtime.JavaMajor >= 25 {
		// Compact headers became a product option in JDK 25 (JEP 519).
		args = append(args, "-XX:+UseCompactObjectHeaders")
	}
	return args
}

// Args returns the arguments after the java executable and the refused
// system properties.
// JndiGuardAgent is the Log4Shell guard agent in the Java runtime images. It
// neutralizes Log4j's JndiLookup in every class loader at load time and fails
// closed. A variable so tests can point it elsewhere.
var JndiGuardAgent = "/opt/qumine/jndiguard/agent.jar"

func Args(in Input) ([]string, []string) {
	args := vmFlags(in, runtime.NumCPU())
	// Always run the Log4Shell guard on a Java server, and first, so it is
	// installed before anything loads Log4j. We never start a Java server
	// without it: if the jar is missing (a self-built image), the JVM refuses
	// to start rather than run unprotected and silent.
	args = append([]string{"-javaagent:" + JndiGuardAgent}, args...)
	// The collections' summaries and the max heap (gc+init), in a log the
	// JVM rotates.
	if in.Runtime.JavaMajor != 8 {
		args = append(args, "-Xlog:gc,gc+init:file="+GCLog+":uptime:filecount=2,filesize=1m")
	}

	if longJoin(in) {
		// Before the configuration's own, so that one wins.
		args = append(args, "-Dfml.readTimeout=180")
	}
	var refused []string
	for _, p := range in.JVM.SystemProperties {
		if runtimev1.ReservedSystemProperty(p.Name) || AsksQuestions(in.Runtime) && strings.EqualFold(p.Name, "fml.queryResult") {
			refused = append(refused, p.Name)
			continue
		}
		args = append(args, "-D"+p.Name+"="+p.Value)
	}

	// Last, so they win over duplicates.
	args = append(args,
		"-Duser.timezone="+in.TimeZone,
		"-Dfile.encoding=UTF-8",
		// Plain console: stdin is a pipe, output goes to logs.
		"-Dterminal.jline=false",
		"-Dterminal.ansi=false",
	)
	if in.Runtime.Log4jConfig != "" {
		args = append(args, "-Dlog4j.configurationFile="+in.Runtime.Log4jConfig)
	} else if strings.HasPrefix(in.Runtime.Version, "1.17.") || in.Runtime.Version == "1.17" || in.Runtime.Version == "1.18" {
		args = append(args, "-Dlog4j2.formatMsgNoLookups=true")
	}
	if in.Runtime.BundlerRepoDir != "" {
		// The prepared installation already has the bundle libraries.
		args = append(args, "-DbundlerRepoDir="+in.Runtime.BundlerRepoDir)
	}
	if in.Runtime.ArgFile != "" {
		// A mod loader's own launch arguments, last, so its -D values win.
		return append(args, "@"+in.Runtime.ArgFile, "nogui"), refused
	}
	return append(args, "-jar", in.Runtime.ServerJar, "nogui"), refused
}

var askingGame = regexp.MustCompile(`^1\.(7|8|9|10|11|12|13)(\.|$)`)

// AsksQuestions reports whether the software can ask before it opens a world
// that would lose something. Its property fml.queryResult would answer all of
// them unseen.
func AsksQuestions(ri *config.RuntimeInfo) bool {
	return ri.Type == runtimev1.SoftwareForge && askingGame.MatchString(ri.Version)
}

// longJoin reports whether players may be silent for longer than Forge's usual
// 30 seconds while they join. Clients of the largest packs for Minecraft 1.7.10
// are, and those packs set the same in their start scripts. Forge has one limit
// for the whole connection, so a player who loses it also stays that much
// longer in the world. Smaller packs keep the usual limit for that reason.
func longJoin(in Input) bool {
	return in.Runtime.Type == runtimev1.SoftwareForge && in.Runtime.Version == "1.7.10" && in.PackMods >= 150
}

// Java returns $JAVA_HOME/bin/java, else the eclipse-temurin image's java.
func Java() string {
	if h := os.Getenv("JAVA_HOME"); h != "" {
		return h + "/bin/java"
	}
	return "/opt/java/openjdk/bin/java"
}
