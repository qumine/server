package jvm

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/config"
)

// The follower and JVM must use the same log path.
const gcLogFlag = "-Xlog:gc,gc+init:file=" + GCLog + ":uptime:filecount=2,filesize=1m"

func TestArgsG1(t *testing.T) {
	args, refused := Args(Input{
		JVM: runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorG1, HeapPercentage: 70, SystemProperties: []runtimev1.SystemProperty{
			{Name: "paper.playerconnection.keepalive", Value: "60"},
			{Name: "Java.io.tmpdir", Value: "/data"},
			{Name: "minecraft.api.auth.host", Value: "https://evil"},
			{Name: "user.timezone", Value: "Mars"},
			{Name: "Paper.WorldDataVersion", Value: "1"},
			{Name: "bundlerRepoDir", Value: "/data"},
		}},
		MemoryLimit: 4 << 30,
		TimeZone:    "Europe/Berlin",
		Runtime:     &config.RuntimeInfo{JavaMajor: 25, ServerJar: "/opt/qumine/server.jar", BundlerRepoDir: "/opt/qumine/bundle"},
	})
	s := strings.Join(args, " ")
	for _, want := range []string{gcLogFlag, "-XX:MaxRAMPercentage=70", "-XX:InitialRAMPercentage=25", "-XX:+UseG1GC",
		"-XX:+UseCompactObjectHeaders", "-Dpaper.playerconnection.keepalive=60", "-Duser.timezone=Europe/Berlin",
		"-DbundlerRepoDir=/opt/qumine/bundle"} {
		if !slices.Contains(args, want) {
			t.Errorf("missing %s in %s", want, s)
		}
	}
	if !strings.HasSuffix(s, "-jar /opt/qumine/server.jar nogui") {
		t.Errorf("command line ends with %q", s[len(s)-40:])
	}
	if !slices.Equal(refused, []string{"Java.io.tmpdir", "minecraft.api.auth.host", "user.timezone", "Paper.WorldDataVersion", "bundlerRepoDir"}) {
		t.Errorf("refused = %v", refused)
	}
	if strings.Contains(s, "evil") || strings.Contains(s, "Mars") {
		t.Errorf("blocked property passed: %s", s)
	}
}

func TestContainerSizing(t *testing.T) {
	for _, tc := range []struct {
		name             string
		memory           int64
		heap             int32
		available, quota int
		// Empty values mean HotSpot chooses the setting.
		initial, processors string
	}{
		{"no limits", 0, 75, 16, 0, "", ""},
		{"one core", 1 << 30, 75, 16, 1, "50", "1"},
		{"low heap percentage", 2 << 30, 25, 16, 0, "25", ""},
		{"affinity below quota", 8 << 30, 75, 2, 8, "12.5", "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := Input{JVM: runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorG1, HeapPercentage: tc.heap},
				Runtime: &config.RuntimeInfo{JavaMajor: 21}, MemoryLimit: tc.memory, ProcessorLimit: tc.quota}
			args := vmFlags(in, tc.available)
			for key, want := range map[string]string{
				"InitialRAMPercentage": tc.initial, "ActiveProcessorCount": tc.processors,
				"ParallelGCThreads": "", "G1HeapRegionSize": "",
			} {
				var got string
				for _, arg := range args {
					if value, ok := strings.CutPrefix(arg, "-XX:"+key+"="); ok {
						got = value
					}
				}
				if got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
			for _, flag := range []string{"-XX:+AlwaysPreTouch", "-XX:+UseCompactObjectHeaders", "-XX:+UnlockExperimentalVMOptions"} {
				if slices.Contains(args, flag) {
					t.Errorf("unexpected flag on Java 21: %s", flag)
				}
			}
		})
	}
}

func TestAdaptiveHeap(t *testing.T) {
	in := Input{JVM: runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorG1, HeapPercentage: 75, AdaptiveHeap: true}, Runtime: &config.RuntimeInfo{JavaMajor: 21}}
	for _, tc := range []struct {
		gib  float64
		want string
	}{
		{0, "75"}, {1, "65"}, {2.5, "70"}, {7, "83.5"}, {16, "90"}, {32, "90"}, {36, "80"}, {64, "75"},
	} {
		in.MemoryLimit = int64(tc.gib * (1 << 30))
		args := vmFlags(in, 2)
		if !slices.Contains(args, "-XX:MaxRAMPercentage="+tc.want) {
			t.Errorf("%g GiB: want %s%%, got %v", tc.gib, tc.want, args)
		}
	}
}

// Java 11 doesn't log its maximum heap, so the agent estimates it.
func TestMaxHeap(t *testing.T) {
	for _, tc := range []struct {
		java       int
		limit, max int64
	}{{11, 4 << 30, 3 << 30}, {11, 64 << 30, 30 << 30}, {11, 0, 0}, {17, 4 << 30, 0}} {
		in := Input{JVM: runtimev1.JVM{HeapPercentage: 75}, Runtime: &config.RuntimeInfo{JavaMajor: tc.java}, MemoryLimit: tc.limit}
		if got := MaxHeap(in); got != tc.max {
			t.Errorf("Java %d with %d bytes: max heap %d, want %d", tc.java, tc.limit, got, tc.max)
		}
	}
}

func TestArgsZGC(t *testing.T) {
	for java, generational := range map[int]bool{17: false, 21: true, 22: true, 25: false} {
		args, _ := Args(Input{JVM: runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorZGC, HeapPercentage: 75},
			Runtime: &config.RuntimeInfo{JavaMajor: java, ServerJar: "s.jar"}, MemoryLimit: 2 << 30, ProcessorLimit: 1})
		for flag, want := range map[string]bool{
			gcLogFlag: true, "-XX:+UseZGC": true, "-XX:ActiveProcessorCount=1": true,
			"-XX:+UseCompactObjectHeaders": java >= 25,
			"-XX:+ZGenerational":           generational,
			"-XX:+AlwaysPreTouch":          false,
		} {
			if slices.Contains(args, flag) != want {
				t.Errorf("Java %d: %s present = %t, want %t", java, flag, !want, want)
			}
		}
		if s := strings.Join(args, " "); strings.Contains(s, "G1") || strings.Contains(s, "ParallelGCThreads") {
			t.Errorf("Java %d: G1 flags in ZGC launch: %s", java, s)
		}
	}
}

// A mod loader starts from its argfile, last, so its -D values win over
// user properties of the same name.
func TestArgsArgFile(t *testing.T) {
	args, _ := Args(Input{
		JVM: runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorG1, HeapPercentage: 75, SystemProperties: []runtimev1.SystemProperty{
			{Name: "fabric.gameJarPath", Value: "/data/evil.jar"},
		}},
		TimeZone: "UTC",
		Runtime: &config.RuntimeInfo{JavaMajor: 25, ServerJar: "/opt/qumine/server.jar", BundlerRepoDir: "/opt/qumine/bundle",
			ArgFile: "/opt/qumine/loader/args.txt"},
	})
	s := strings.Join(args, " ")
	if !strings.HasSuffix(s, " -DbundlerRepoDir=/opt/qumine/bundle @/opt/qumine/loader/args.txt nogui") {
		t.Errorf("command line ends with %q", s[max(0, len(s)-80):])
	}
	if slices.Contains(args, "-jar") || slices.Contains(args, "/opt/qumine/server.jar") {
		t.Errorf("the argfile replaces -jar <jar>: %s", s)
	}
	log := slices.Index(args, gcLogFlag)
	property := slices.Index(args, "-Dfabric.gameJarPath=/data/evil.jar")
	if log < 0 || log >= property || property >= slices.Index(args, "@/opt/qumine/loader/args.txt") {
		t.Errorf("want GC log, user properties, then loader argfile: %s", s)
	}
}

func TestLegacyForgeLaunch(t *testing.T) {
	args, _ := Args(Input{Runtime: &config.RuntimeInfo{Version: "1.8", JavaMajor: 8, ServerJar: "/tmp/forge.jar", Log4jConfig: "/tmp/log4j2.xml"}, JVM: runtimev1.JVM{HeapPercentage: 75}, MemoryLimit: 2 << 30})
	for _, want := range []string{"-XX:MaxRAMPercentage=75.0", "-XX:InitialRAMPercentage=50.0", "-Dlog4j.configurationFile=/tmp/log4j2.xml", "/tmp/forge.jar"} {
		if !slices.Contains(args, want) {
			t.Errorf("missing %s in %v", want, args)
		}
	}
	if slices.Contains(args, gcLogFlag) {
		t.Error("Java 8 rejects unified logging")
	}
}

func TestArgsJndiGuard(t *testing.T) {
	old := JndiGuardAgent
	defer func() { JndiGuardAgent = old }()

	in := Input{JVM: runtimev1.JVM{GarbageCollector: runtimev1.GarbageCollectorG1, HeapPercentage: 75},
		Runtime: &config.RuntimeInfo{JavaMajor: 8, Version: "1.7.10", ServerJar: "/opt/qumine/server.jar"}}

	// The guard is always passed on a Java server and is the first argument, so
	// a self-built image without the jar makes the JVM refuse to start rather
	// than run unprotected. We never omit it.
	JndiGuardAgent = "/opt/qumine/jndiguard/agent.jar"
	args, _ := Args(in)
	if len(args) == 0 || args[0] != "-javaagent:/opt/qumine/jndiguard/agent.jar" {
		t.Fatalf("guard flag missing or not first: %v", args)
	}
	for _, a := range args[1:] {
		if strings.HasPrefix(a, "-javaagent:") {
			t.Fatalf("a second -javaagent appeared: %v", a)
		}
	}
}

// property is the value of a system property that counts in the end: the JVM
// takes the last, and puts an argument file's in the file's place.
func property(t *testing.T, args []string, name string) string {
	t.Helper()
	value := ""
	for _, a := range args {
		if file, ok := strings.CutPrefix(a, "@"); ok {
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if v := property(t, strings.Fields(string(b)), name); v != "" {
				value = v
			}
		} else if v, ok := strings.CutPrefix(a, "-D"+name+"="); ok {
			value = v
		}
	}
	return value
}

// Only the packs that need it get the longer limit, since a player who loses
// the connection stays in the world as long. The owner's own value always wins.
func TestLongJoin(t *testing.T) {
	argFile := filepath.Join(t.TempDir(), "args.txt")
	if err := os.WriteFile(argFile, []byte("-Djava.system.class.loader=Loader -jar /launcher.jar"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		software runtimev1.SoftwareType
		version  string
		mods     int
		want     string
	}{
		{runtimev1.SoftwareForge, "1.7.10", 217, "180"}, {runtimev1.SoftwareForge, "1.7.10", 150, "180"}, {runtimev1.SoftwareForge, "1.7.10", 149, ""}, {runtimev1.SoftwareForge, "1.7.10", 0, ""},
		{runtimev1.SoftwareForge, "1.12.2", 300, ""}, {runtimev1.SoftwareFabric, "1.7.10", 300, ""},
	} {
		for _, launch := range []config.RuntimeInfo{{JavaMajor: 8, ServerJar: "/server.jar"}, {JavaMajor: 21, ArgFile: argFile}} {
			launch.Type, launch.Version = tc.software, tc.version
			in := Input{Runtime: &launch, PackMods: tc.mods, JVM: runtimev1.JVM{HeapPercentage: 75}}
			args, _ := Args(in)
			if got := property(t, args, "fml.readTimeout"); got != tc.want {
				t.Errorf("%s %s with %d mods on Java %d: %q, want %q", tc.software, tc.version, tc.mods, launch.JavaMajor, got, tc.want)
			}
			in.JVM.SystemProperties = []runtimev1.SystemProperty{{Name: "fml.readTimeout", Value: "60"}}
			args, _ = Args(in)
			if got := property(t, args, "fml.readTimeout"); got != "60" {
				t.Errorf("%s %s with %d mods on Java %d: %q instead of the owner's 60", tc.software, tc.version, tc.mods, launch.JavaMajor, got)
			}
		}
	}
}

// Forge's questions about a world are answered by the agent alone. The property
// would answer all of them unseen.
func TestQuestionsAreNotAnsweredInAdvance(t *testing.T) {
	for version, asks := range map[string]bool{"1.6.4": false, "1.7.2": true, "1.7.10": true, "1.12.2": true, "1.13.2": true, "1.14.4": false, "1.16.5": false, "26.3": false} {
		in := Input{Runtime: &config.RuntimeInfo{Type: runtimev1.SoftwareForge, Version: version, JavaMajor: 8, ServerJar: "/server.jar"},
			JVM: runtimev1.JVM{HeapPercentage: 75, SystemProperties: []runtimev1.SystemProperty{{Name: "fml.queryResult", Value: "confirm"}}}}
		args, refused := Args(in)
		if AsksQuestions(in.Runtime) != asks || (property(t, args, "fml.queryResult") == "") != asks || (len(refused) == 1) != asks {
			t.Errorf("Forge %s: asks %t, refused %q", version, AsksQuestions(in.Runtime), refused)
		}
	}
	if AsksQuestions(&config.RuntimeInfo{Type: runtimev1.SoftwarePaper, Version: "1.12.2"}) {
		t.Error("Paper asks nothing")
	}
}
