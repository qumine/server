// Package jvm builds the server's Java command line. There are no
// free-form arguments, and -D properties are filtered.
package jvm

import (
	"fmt"
	"os"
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
	// Above 32 GiB, hold the target at 28.8 GiB until the old 75% policy
	// catches up. This avoids pushing G1 past compressed oops earlier.
	return max(75, min(90, 90*32/gib))
}

// vmFlags uses the CPUs available to the process, including CPU affinity.
func vmFlags(in Input, cpus int) []string {
	// Java 8 requires a decimal point on percentage options.
	percentage := func(n float64) string {
		value := strconv.FormatFloat(n, 'f', -1, 64)
		if in.Runtime != nil && in.Runtime.JavaMajor == 8 && !strings.Contains(value, ".") {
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
	javaMajor := 0
	if in.Runtime != nil {
		javaMajor = in.Runtime.JavaMajor
	}
	if in.JVM.GarbageCollector == runtimev1.GarbageCollectorZGC {
		args = append(args, zgcFlags(javaMajor)...)
	} else {
		args = append(args, "-XX:+UseG1GC")
	}
	if javaMajor >= 25 {
		// Compact headers became a product option in JDK 25 (JEP 519).
		args = append(args, "-XX:+UseCompactObjectHeaders")
	}
	return args
}

// Args returns the arguments after the java executable and the refused
// system properties.
func Args(in Input) ([]string, []string) {
	args := vmFlags(in, runtime.NumCPU())
	// The collections' summaries and the max heap (gc+init), in a log the
	// JVM rotates. Before the user's flags, so a user's -Xlog still works.
	if in.Runtime == nil || in.Runtime.JavaMajor != 8 {
		args = append(args, "-Xlog:gc,gc+init:file="+GCLog+":uptime:filecount=2,filesize=1m")
	}

	var refused []string
	for _, p := range in.JVM.SystemProperties {
		if runtimev1.ReservedSystemProperty(p.Name) {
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
	jar, argFile := "", ""
	if in.Runtime != nil {
		jar, argFile = in.Runtime.ServerJar, in.Runtime.ArgFile
		if in.Runtime.Log4jConfig != "" {
			args = append(args, "-Dlog4j.configurationFile="+in.Runtime.Log4jConfig)
		} else if strings.HasPrefix(in.Runtime.Version, "1.17.") || in.Runtime.Version == "1.17" || in.Runtime.Version == "1.18" {
			args = append(args, "-Dlog4j2.formatMsgNoLookups=true")
		}
		if in.Runtime.BundlerRepoDir != "" {
			// The prepared installation already has the bundle libraries.
			args = append(args, "-DbundlerRepoDir="+in.Runtime.BundlerRepoDir)
		}
	}
	if argFile != "" {
		// A mod loader's own launch arguments, last, so its -D values win.
		return append(args, "@"+argFile, "nogui"), refused
	}
	args = append(args, "-jar", jar, "nogui")
	return args, refused
}

// Java returns $JAVA_HOME/bin/java, else the eclipse-temurin image's java.
func Java() string {
	if h := os.Getenv("JAVA_HOME"); h != "" {
		return h + "/bin/java"
	}
	return "/opt/java/openjdk/bin/java"
}
