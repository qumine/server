package agent

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the agent start this test binary as its server: with
// FAKE_PORT set it plays Minecraft instead of running the tests.
func TestMain(m *testing.M) {
	if port := os.Getenv("FAKE_PORT"); port != "" {
		fakeServer(port)
	}
	m.Run()
}

// exit skips the second a race-enabled binary sleeps in os.Exit.
func exit(code int) { syscall.Exit(code) }

func fakeLog(format string, args ...any) {
	fmt.Printf("[%s] [Server thread/INFO]: %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// fakeServer answers status pings on port (after a PROXY v2 header when
// config/paper-global.yml enables proxy-protocol), writes a world and
// answers console commands on stdin.
func fakeServer(port string) {
	proxy := false
	if b, err := os.ReadFile("config/paper-global.yml"); err == nil && strings.Contains(string(b), "proxy-protocol: true") {
		proxy = true
	}
	if b, err := os.ReadFile("eula.txt"); err != nil || !strings.Contains(string(b), "eula=true") {
		fmt.Println("You need to agree to the EULA in order to run the server.")
		exit(1)
	}
	fakeQuestions()
	if os.Getenv("FAKE_START_FAILS") != "" {
		// As NeoForge does when a mod fails to load.
		if os.Getenv("FAKE_START_FAILS") == "asked" {
			fakeLog("Loading")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		}
		fakeLog("Failed to create mod instance. ModID: fastquit, class com.kingcontaria.fastquit.FastQuit")
		fmt.Println("java.lang.reflect.InvocationTargetException: null\n\tat java.base/java.lang.reflect.Constructor.newInstance(Unknown Source)")
		fmt.Println("Caused by: java.lang.RuntimeException: Attempted to load class net/minecraft/client/gui/screens/Screen for invalid dist DEDICATED_SERVER")
		fakeLog("Failed to start the minecraft server")
		exit(0)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Println("FAILED TO BIND TO PORT:", err)
		exit(1)
	}
	if err := os.MkdirAll("world", 0o755); err != nil {
		panic(err)
	}
	level, _ := os.ReadFile(os.Getenv("FAKE_LEVEL_DAT"))
	if err := os.WriteFile("world/level.dat", level, 0o644); err != nil {
		panic(err)
	}
	go fakeStatus(ln, proxy)
	fakeLog("Done (0.1s)! For help, type \"help\" (args: %s)", strings.Join(os.Args[1:], " "))

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM)
	go func() {
		<-sigs
		fakeLog("received SIGTERM")
		exit(143)
	}()

	sc := bufio.NewScanner(os.Stdin)
	saving, frozen, slowSave := true, false, false
	for sc.Scan() {
		cmd := strings.TrimPrefix(sc.Text(), "/") // as Forge before 1.14 gets some
		if frozen {
			continue // a hung main thread answers nothing, not even stop
		}
		switch cmd {
		case "disable-status":
			_ = ln.Close()
		case "freeze":
			frozen = true
		case "slow-save":
			slowSave = true
		case "save-off":
			if !saving {
				fakeLog("Saving is already turned off")
			} else {
				saving = false
				fakeLog("Automatic saving is now disabled")
			}
		case "save-on":
			if saving {
				fakeLog("Saving is already turned on")
			} else {
				saving = true
				fakeLog("Automatic saving is now enabled")
			}
		case "save-all flush":
			if slowSave {
				fakeLog("Saving the game (still saving)")
				continue
			}
			fakeLog("Saving the game (this may take a moment!)")
			fakeLog("Saved the game")
		case "stop":
			fakeLog("Stopping the server (saving=%v)", saving)
			exit(0)
		case "crash":
			fmt.Fprintln(os.Stderr, "java.lang.IllegalStateException: simulated crash")
			exit(3)
		default:
			if name, ok := strings.CutPrefix(cmd, "op "); ok {
				fakeLog("Made %s a server operator", name)
			} else if name, ok := strings.CutPrefix(cmd, "deop "); ok {
				fakeLog("Made %s no longer a server operator", name)
			} else {
				fakeLog("command: %s", cmd)
			}
		}
	}
	fakeLog("stdin closed")
	exit(0)
}

// fakeQuestions asks as Forge before 1.14 does, once for each file named in
// FAKE_QUESTIONS that exists. The world only changes once all are confirmed. A
// file that starts with printMarker is only printed, as a mod might. With
// FAKE_WAIT, the server first waits for the file named there.
func fakeQuestions() {
	if os.Getenv("FAKE_QUESTIONS") == "" {
		return
	}
	if name := os.Getenv("FAKE_WAIT"); name != "" {
		fakeLog("Loading")
		for _, err := os.Stat(name); err != nil; _, err = os.Stat(name) {
			time.Sleep(time.Millisecond)
		}
	}
	in := bufio.NewReader(os.Stdin)
	for name := range strings.SplitSeq(os.Getenv("FAKE_QUESTIONS"), ":") {
		b, err := os.ReadFile(name)
		if err != nil {
			continue
		}
		q, printed := strings.CutPrefix(string(b), printMarker)
		fakeLog("Run the command /fml confirm or ignore this chat")
		fmt.Printf("[12:00:00] [Server thread/WARN] [FML]: Forge Mod Loader detected missing blocks/items.\n\n%s\n\n\nRun the command /fml confirm or or /fml cancel to proceed.\nAlternatively start the server with -Dfml.queryResult=confirm\n", q) //nolint:dupword // Forge says it twice
		if printed {
			continue
		}
		answer, _ := in.ReadString('\n')
		fakeLog("answered %s", strings.TrimSpace(answer))
		if strings.TrimSpace(answer) != "/fml confirm" {
			if os.Getenv("FAKE_IGNORES_CANCEL") != "" {
				_, _ = in.ReadString('\n') // the stop
			}
			exit(0)
		}
		if os.Getenv("FAKE_CRASHES") != "" {
			exit(1)
		}
	}
}

const printMarker = "printed only\n"

func fakeStatus(ln net.Listener, proxy bool) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			r := bufio.NewReader(c)
			if proxy {
				hdr := make([]byte, 16)
				if _, err := io.ReadFull(r, hdr); err != nil || !bytes.HasPrefix(hdr, []byte("\r\n\r\n\x00\r\nQUIT\n")) {
					return
				}
				if _, err := r.Discard(int(binary.BigEndian.Uint16(hdr[14:]))); err != nil {
					return
				}
			}
			for range 2 { // handshake, status request
				n, err := binary.ReadUvarint(r)
				if err != nil {
					return
				}
				if _, err := r.Discard(int(n)); err != nil {
					return
				}
			}
			js, _ := json.Marshal(map[string]any{"version": map[string]any{"name": "Fake", "protocol": 1},
				"players": map[string]any{"online": 1, "max": 7}})
			var p bytes.Buffer
			p.WriteByte(0)
			p.Write(binary.AppendUvarint(nil, uint64(len(js))))
			p.Write(js)
			_, _ = c.Write(binary.AppendUvarint(nil, uint64(p.Len())))
			_, _ = c.Write(p.Bytes())
		}()
	}
}
