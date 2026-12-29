package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klauspost/compress/zstd"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/access"
	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fakes3"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/world"
)

// Waits on the agent subprocess are bounded so a failure shows its output.
const bound = 30 * time.Second

// Concurrent runs of this package start 100 ports apart.
var nextPort = 20000 + os.Getpid()%100*100

// freePort returns a port below the ephemeral ranges of Linux and macOS, so
// no other package's listener or connection takes it before the server does.
func freePort(t *testing.T) int {
	t.Helper()
	for range 100 {
		port := nextPort
		nextPort++
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			ln.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

// client never leaves a spare idle connection behind: the agent's graceful
// shutdown would wait three seconds for it.
var client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

// output collects the server's console or the agent's log, and wakes
// waiters on every write.
type output struct {
	mu      sync.Mutex
	b       bytes.Buffer
	written chan struct{}
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.b.Write(p)
	if o.written != nil {
		close(o.written)
		o.written = nil
	}
	return len(p), nil
}

func (o *output) String() string { o.mu.Lock(); defer o.mu.Unlock(); return o.b.String() }

type harness struct {
	t       *testing.T
	opts    Options
	api     string
	token   string
	output  *output // the server's console
	logs    *output // the agent's log
	dataDir string
	access  string
	cgroup  string // the sampler's cgroup tree, missing unless a test writes it
	gcLog   string // the GC log the sampler follows
	done    chan int
	stop    chan os.Signal
	cancel  context.CancelFunc
}

const plugin = "fake plugin jar"

func newHarness(t *testing.T, serverJSON string) *harness {
	t.Helper()
	dir := t.TempDir()
	h := &harness{t: t, token: "agent-token", output: &output{}, logs: &output{}, dataDir: filepath.Join(dir, "data"), done: make(chan int, 1), stop: make(chan os.Signal, 4)}
	if err := os.MkdirAll(h.dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.cgroup, h.gcLog = fakeResources(t, dir)
	addons := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, plugin) }))
	sum := sha256.Sum256([]byte(plugin))
	serverJSON = strings.ReplaceAll(serverJSON, "ADDON_SUM", "sha256:"+hex.EncodeToString(sum[:]))
	if !strings.Contains(serverJSON, `"eulaAccepted"`) {
		serverJSON = `{"eulaAccepted":true,` + strings.TrimPrefix(serverJSON, "{")
	}

	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ri, _ := json.Marshal(config.RuntimeInfo{Type: "Paper", Version: "26.3", JavaMajor: 25, DataVersion: 5023, ServerJar: "/opt/qumine/server.jar"})
	h.access = write("access.json", `{"operators":[{"uuid":"069a79f4-44e9-4726-a5be-fca90e38aaf5","name":"Notch","level":4}]}`)
	gamePort := freePort(t)
	h.api = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h.opts = Options{
		Paths: config.Paths{
			Config:      write("config.json", `{"runtime":{"type":"Paper","version":"26.3"},"server":`+serverJSON+`,"pod":{"memory":"1Gi"}}`),
			Access:      h.access,
			Data:        h.dataDir,
			AgentToken:  write("token", h.token+"\n"),
			Termination: filepath.Join(dir, "termination-log"),
			RuntimeInfo: write("runtime.json", string(ri)),
		},
		ListenAddr:         h.api,
		GameAddr:           fmt.Sprintf("127.0.0.1:%d", gamePort),
		Output:             h.output,
		Log:                slog.New(slog.NewTextHandler(h.logs, nil)),
		Stop:               h.stop,
		Java:               self, // see TestMain
		Downloader:         fetch.Downloader{Client: addons.Client()},
		Resolver:           accounts{"notch": "069a79f4-44e9-4726-a5be-fca90e38aaf5", "jeb_": "853c80ef-3c37-49fd-aa49-938b674adae6"},
		AccessPollInterval: 20 * time.Millisecond,
		PingInterval:       20 * time.Millisecond,
	}
	t.Setenv("FAKE_PORT", strconv.Itoa(gamePort))
	// The fake server runs in the data directory.
	level, err := filepath.Abs("../world/testdata/level.dat")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_LEVEL_DAT", level)
	return h
}

func levelDat(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../world/testdata/level.dat")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func openDir(t *testing.T, path string) *datadir.Dir {
	t.Helper()
	d, err := datadir.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// accounts maps lower-case player names to their UUIDs.
type accounts map[string]string

func (a accounts) Resolve(_ context.Context, name string) (string, error) {
	if u, ok := a[strings.ToLower(name)]; ok {
		return u, nil
	}
	return "", access.ErrNoAccount
}

func (h *harness) start() {
	ctx, cancel := context.WithCancel(h.t.Context())
	h.cancel = cancel
	go func() { h.done <- Run(ctx, h.opts) }()
}

func (h *harness) wait() int {
	h.t.Helper()
	select {
	case code := <-h.done:
		return code
	case <-time.After(bound):
		h.t.Fatalf("agent did not exit; output:\n%s\nagent log:\n%s", h.output.String(), h.logs.String())
		return -1
	}
}

// waitOutput returns once the server printed s.
func (h *harness) waitOutput(s string) {
	h.t.Helper()
	h.waitFor(h.output, s)
}

// waitLog returns once the agent logged one of s.
func (h *harness) waitLog(s ...string) {
	h.t.Helper()
	h.waitFor(h.logs, s...)
}

func (h *harness) waitFor(o *output, s ...string) {
	h.t.Helper()
	timeout := time.After(bound)
	for {
		o.mu.Lock()
		found := slices.ContainsFunc(s, func(s string) bool { return strings.Contains(o.b.String(), s) })
		if o.written == nil {
			o.written = make(chan struct{})
		}
		written := o.written
		o.mu.Unlock()
		if found {
			return
		}
		select {
		case <-written:
		case <-timeout:
			h.t.Fatalf("none of %q; output:\n%s\nagent log:\n%s", s, h.output.String(), h.logs.String())
		}
	}
}

// waitReady returns once the agent saw the server accept players.
func (h *harness) waitReady() {
	h.t.Helper()
	h.waitLog("server accepts players")
	if !h.ready() {
		h.t.Fatal("not ready after the server accepted players")
	}
}

func (h *harness) request(method, path string, body any) (int, []byte) {
	h.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "http://"+h.api+path, r)
	req.Header.Set("Authorization", "Bearer "+h.token)
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (h *harness) status() agentv1.Status {
	h.t.Helper()
	code, body := h.request("GET", "/v1/status", nil)
	var st agentv1.Status
	if err := json.Unmarshal(body, &st); code != 200 || err != nil {
		h.t.Fatalf("status %d %s", code, body)
	}
	return st
}

func (h *harness) ready() bool {
	resp, err := client.Get("http://" + h.api + "/readyz")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// backup starts a live backup into a fake S3 on loopback, where the
// agent's own HTTP client reaches it.
func (h *harness) backup(id string) *fakes3.Server {
	h.t.Helper()
	s3 := fakes3.New(h.t)
	loop := httptest.NewServer(s3.Handler())
	h.t.Cleanup(loop.Close)
	h.t.Setenv("QUMINE_BACKUP_ORIGIN", loop.URL)
	req := agentv1.BackupRequest{ID: id, Upload: agentv1.Upload{PartURLs: s3.PartURLs(loop.URL, 50), PartSize: agentv1.MinPartSize, MaxBytes: 1 << 30}}
	if code, body := h.request("POST", "/v1/backups", req); code != 202 {
		h.t.Fatalf("backup %d %s", code, body)
	}
	return s3
}

const paperServer = `{
  "software": {"type": "Paper", "version": "26.3"},
  "game": {"motd": "Test", "maxPlayers": 7},
  "addons": [{"name": "Fake", "kind": "Plugin", "url": "https://cdn.example/plugin.jar", "checksum": "ADDON_SUM"}],
  "jvm": {"garbageCollector": "G1", "heapPercentage": 70},
  "timeZone": "UTC",
  "proxyProtocol": "V2",
  "properties": [{"name": "op-permission-level", "value": "2"}]
}`

func (h *harness) scrape() string {
	h.t.Helper()
	resp, err := client.Get("http://" + h.opts.MetricsAddr + "/metrics")
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		h.t.Fatalf("scrape: %d %v", resp.StatusCode, err)
	}
	return string(b)
}

func TestUnresponsiveStop(t *testing.T) {
	h := newHarness(t, vanillaServer)
	h.opts.UnresponsiveTimeout = 50 * time.Millisecond
	h.opts.ReadyPingInterval = 20 * time.Millisecond
	h.start()
	h.waitReady()
	if code, _ := h.request("POST", "/v1/console", agentv1.ConsoleRequest{Command: "disable-status"}); code != 204 {
		t.Fatal(code)
	}
	if code := h.wait(); code != 0 || !strings.Contains(h.output.String(), "Stopping the server (saving=true)") {
		t.Fatalf("exit %d: %s", code, h.output.String())
	}
}

func TestRunLifecycle(t *testing.T) {
	h := newHarness(t, paperServer)
	h.opts.MetricsAddr = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	h.start()
	h.waitReady() // through a PROXY v2 LOCAL ping

	if st := h.status(); st.State != agentv1.StateRunning || st.Players.Max != 7 || st.Players.Online != 1 || st.StartedAt.IsZero() {
		t.Errorf("unexpected status: %+v", st)
	}
	// Preparation is done, so file writes are open again.
	if code, body := h.request("PUT", "/v1/files/notes.txt", "hello"); code != 204 {
		t.Errorf("PUT on a running server = %d %s, want 204", code, body)
	}

	if code, body := h.request("POST", "/v1/console", agentv1.ConsoleRequest{Command: "say hello"}); code != 204 {
		t.Fatalf("console %d %s", code, body)
	}
	h.waitOutput("command: say hello")

	s3 := h.backup("b1")
	h.waitLog(`msg="backup succeeded" backup=b1`, `msg="backup failed" backup=b1`)
	var op agentv1.BackupOperation
	code, body := h.request("GET", "/v1/backups/b1", nil)
	if err := json.Unmarshal(body, &op); code != 200 || err != nil || op.Phase != agentv1.PhaseSucceeded {
		t.Fatalf("backup %d %s", code, body)
	}
	metrics := h.scrape()
	for _, want := range []string{"qumine_server_data_available_bytes ", "qumine_server_data_capacity_bytes ", "qumine_server_ready 1\n", "qumine_server_last_successful_ping_timestamp_seconds ", "qumine_server_consecutive_ping_failures 0\n", "qumine_server_players_online 1\n", "qumine_server_players_max 7\n", `qumine_server_backups_total{result="success"} 1`, "qumine_server_backup_duration_seconds_count 1", "qumine_server_backup_save_pause_seconds_count 1", "go_goroutines "} {
		if !strings.Contains(metrics, want) {
			t.Errorf("missing metric %q", want)
		}
	}
	if strings.Contains(metrics, h.token) || strings.Contains(metrics, "Notch") || strings.Contains(metrics, "say hello") {
		t.Error("private data in scrape")
	}
	if code, _ := h.request("GET", "/metrics", nil); code == 200 {
		t.Error("management listener exposes metrics")
	}
	resp, err := client.Get("http://" + h.opts.MetricsAddr + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Error("management route on scrape listener")
	}
	logs := h.output.String()
	iOff, iSaved, iOn := strings.Index(logs, "Automatic saving is now disabled"), strings.Index(logs, "Saved the game"), strings.Index(logs, "Automatic saving is now enabled")
	if iOff < 0 || iSaved < iOff || iOn < iSaved {
		t.Errorf("save sequence wrong: off=%d saved=%d on=%d", iOff, iSaved, iOn)
	}
	names := tarNames(t, s3.Object(t))
	for _, want := range []string{"world/level.dat", "plugins/Fake.jar", ".qumine/addons.json", datadir.SoftwareMarker} {
		if !strings.Contains(names, want+",") {
			t.Errorf("archive lacks %s: %s", want, names)
		}
	}

	// "op" grants the level the server started with (2), whatever the
	// file says now.
	propsPath := filepath.Join(h.dataDir, "server.properties")
	serverProps, err := os.ReadFile(propsPath)
	if err != nil || !bytes.Contains(serverProps, []byte("op-permission-level=2\n")) {
		t.Fatalf("server.properties: %s %v", serverProps, err)
	}
	if err := os.WriteFile(propsPath, bytes.Replace(serverProps, []byte("op-permission-level=2"), []byte("op-permission-level=4"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	// Kubelet replaces the file, it never edits it in place.
	tmp := h.access + ".new"
	jeb := `{"name":"jeb_","uuid":"853c80ef-3c37-49fd-aa49-938b674adae6"}`
	if err := os.WriteFile(tmp, []byte(`{"allowlist":{"enabled":true,"enforce":true,"players":[`+jeb+`]},"operators":[{"level":3,`+jeb[1:]+`]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, h.access); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"command: whitelist reload", "command: whitelist on", "Made Notch no longer a server operator", "Made jeb_ a server operator"} {
		h.waitOutput(line)
	}

	// Stop (SIGTERM in the Pod) while a backup waits for its save: the
	// backup turns saving back on before "stop", and the agent exits 0.
	if code, _ := h.request("POST", "/v1/console", agentv1.ConsoleRequest{Command: "slow-save"}); code != 204 {
		t.Fatalf("console %d", code)
	}
	h.backup("b2")
	h.waitOutput("Saving the game (still saving)")
	h.cancel()
	if code := h.wait(); code != 0 {
		t.Fatalf("exit code %d; output:\n%s", code, h.output.String())
	}
	if !strings.Contains(h.output.String(), "Stopping the server (saving=true)") {
		t.Errorf("server stopped with saving off:\n%s", h.output.String())
	}
}

func tarNames(t *testing.T, data []byte) string {
	t.Helper()
	zr, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	return strings.Join(names, ",") + ","
}

const vanillaServer = `{"software": {"type": "Vanilla", "version": "26.3"}, "game": {"maxPlayers": 7}, "jvm": {"garbageCollector": "G1", "heapPercentage": 75}, "timeZone": "UTC", "proxyProtocol": "None"}`

// One running agent serves resource samples and access changes together.
// The GC log appears after launch, as it does when a real JVM starts. This
// one is Java 11's, without the maximum. The voice relay has no probe here.
func TestRunningStatus(t *testing.T) {
	t.Setenv("QUMINE_VOICE_RELAY", "true")
	h := newHarness(t, vanillaServer)
	ri, _ := json.Marshal(config.RuntimeInfo{Type: "Paper", Version: "26.3", JavaMajor: 11, DataVersion: 5023, ServerJar: "/opt/qumine/server.jar"})
	if err := os.WriteFile(h.opts.Paths.RuntimeInfo, ri, 0o644); err != nil {
		t.Fatal(err)
	}
	const notch = `{"uuid":"069a79f4-44e9-4726-a5be-fca90e38aaf5","name":"Notch","level":4,"bypassesPlayerLimit":false}`
	if err := os.WriteFile(h.access, []byte(`{"generation":3,"operators":[`+notch+`]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	resourcesInterval = 20 * time.Millisecond
	files := map[string]string{
		"cpu.stat":       "usage_usec 4200000\nuser_usec 4000000\nsystem_usec 200000\n",
		"cpu.max":        "150000 100000\n",
		"memory.current": "629145600\n",
		"memory.stat":    "anon 524288000\ninactive_file 104857600\n",
		"memory.max":     "1073741824\n",
	}
	if err := os.MkdirAll(h.cgroup, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(h.cgroup, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h.opts.MetricsAddr = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	h.start()
	h.waitReady()
	if i := h.status().Installation; i == nil || i.Phase != "Ready" || i.PhaseStartedAt.IsZero() {
		t.Fatalf("readiness and startup report disagree: %+v", i)
	}
	// The child should see the same container limits that the API reports.
	h.waitOutput("nogui)")
	args := strings.Fields(h.output.String())
	for _, want := range []string{fmt.Sprintf("-XX:ActiveProcessorCount=%d", min(2, runtime.NumCPU())), "-XX:InitialRAMPercentage=50", "-XX:MaxRAMPercentage=75"} {
		if !slices.Contains(args, want) {
			t.Errorf("server did not receive %s: %s", want, h.output.String())
		}
	}
	h.waitLog("shared voice unavailable")
	// G1 reports the current committed capacity in parentheses, which can be
	// lower than the maximum: 75% of the container's 1 GiB.
	gcLog := "[1.234s] GC(0) Pause Young (Normal) (G1 Evacuation Pause) 158M->14M(512M) 0.745ms\n"
	if err := os.WriteFile(h.gcLog, []byte(gcLog), 0o644); err != nil {
		t.Fatal(err)
	}

	var st agentv1.Status
	deadline := time.Now().Add(bound)
	for {
		st = h.status()
		if st.Resources != nil && st.Resources.Heap != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no resources with a heap: %+v\nagent log:\n%s", st, h.logs.String())
		}
		time.Sleep(resourcesInterval)
	}
	r := st.Resources
	if r.CPUUsageMicros != 4_200_000 || r.CPULimitMillis != 1500 || r.MemoryBytes != 500<<20 || r.MemoryLimitBytes != 1<<30 ||
		len(r.Session) != 16 || r.At.IsZero() || r.Heap.UsedBytes != 14<<20 || r.Heap.MaxBytes != 768<<20 {
		t.Errorf("resources %+v, heap %+v", r, r.Heap)
	}
	metrics := h.scrape()
	for _, want := range []string{"qumine_server_cpu_seconds_total 4.2\n", "qumine_server_cpu_limit_cores 1.5\n", "qumine_server_heap_bytes ", "qumine_server_memory_bytes "} {
		if !strings.Contains(metrics, want) {
			t.Errorf("missing resource %q", want)
		}
	}
	if a := st.Access; a == nil || a.Generation != 3 || a.Error != "" || len(a.OperatorsAdded)+len(a.OperatorsRemoved) != 0 {
		t.Fatalf("access right after the start: %+v", a)
	}

	// "/op jeb_" in game: the server saves ops.json.
	jeb := `{"uuid":"853c80ef-3c37-49fd-aa49-938b674adae6","name":"jeb_","level":3,"bypassesPlayerLimit":false}`
	if err := os.WriteFile(filepath.Join(h.dataDir, "ops.json"), []byte(`[`+notch+`,`+jeb+`]`), 0o644); err != nil {
		t.Fatal(err)
	}
	want := []agentv1.AccessOperator{{UUID: "853c80ef-3c37-49fd-aa49-938b674adae6", Name: "jeb_", Level: 3}}
	if a := h.status().Access; a == nil || a.Generation != 3 || !slices.Equal(a.OperatorsAdded, want) {
		t.Errorf("access after an in-game op: %+v, want added %+v", a, want)
	}

	// An in-game /stop must be a clean exit.
	if code, _ := h.request("POST", "/v1/console", agentv1.ConsoleRequest{Command: "stop"}); code != 204 {
		t.Fatalf("console %d", code)
	}
	if code := h.wait(); code != 0 {
		t.Fatalf("exit code %d after stop", code)
	}
	if msg, err := os.ReadFile(h.opts.Paths.Termination); len(msg) != 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("termination after clean stop = %q, %v", msg, err)
	}
}

// A backup does not outlive a server that exits on its own.
func TestServerExitEndsBackup(t *testing.T) {
	h := newHarness(t, vanillaServer)
	h.start()
	h.waitReady()

	uploading, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	store := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		once.Do(func() { close(uploading) })
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(store.Close)
	t.Cleanup(func() { close(release) })
	t.Setenv("QUMINE_BACKUP_ORIGIN", store.URL)
	parts := []string{store.URL + "/archive?partNumber=1"}
	req := agentv1.BackupRequest{ID: "b1", Upload: agentv1.Upload{PartURLs: parts, PartSize: agentv1.MinPartSize, MaxBytes: 1 << 30}}
	if code, body := h.request("POST", "/v1/backups", req); code != 202 {
		t.Fatalf("backup %d %s", code, body)
	}
	<-uploading
	if code, _ := h.request("POST", "/v1/console", agentv1.ConsoleRequest{Command: "crash"}); code != 204 {
		t.Fatalf("console %d", code)
	}
	if code := h.wait(); code != 3 {
		t.Fatalf("exit code %d", code)
	}
	msg, err := os.ReadFile(h.opts.Paths.Termination)
	if err != nil || !strings.HasPrefix(string(msg), "ServerExited: exit code 3") || !strings.Contains(string(msg), "simulated crash") {
		t.Errorf("termination message = %q, %v", msg, err)
	}
	if !strings.Contains(h.logs.String(), "backup failed") {
		t.Errorf("Run returned while the backup was still running; log:\n%s", h.logs.String())
	}
}

// Without its API the server cannot be managed: it is stopped like at a
// stop signal, and the agent fails.
func TestAPIFailureStopsTheServer(t *testing.T) {
	h := newHarness(t, vanillaServer)
	ln, err := net.Listen("tcp", h.api)
	if err != nil {
		t.Fatal(err)
	}
	h.opts.Listener = ln
	h.start()
	h.waitReady()
	ln.Close()
	if code := h.wait(); code != 1 {
		t.Fatalf("exit code %d; output:\n%s", code, h.output.String())
	}
	if !strings.Contains(h.output.String(), "Stopping the server") {
		t.Errorf("the server was not stopped:\n%s", h.output.String())
	}
	if msg, _ := os.ReadFile(h.opts.Paths.Termination); !strings.HasPrefix(string(msg), agentv1.ReasonAgentAPIFailed+": the agent API stopped") {
		t.Errorf("termination message = %q", msg)
	}
}

// A second stop signal reaches the JVM while the first stop still waits
// for a running backup to turn saving back on.
func TestSecondSignalWhileStopWaits(t *testing.T) {
	h := newHarness(t, vanillaServer)
	h.start()
	h.waitReady()
	if code, _ := h.request("POST", "/v1/console", agentv1.ConsoleRequest{Command: "freeze"}); code != 204 {
		t.Fatalf("console %d", code)
	}
	h.backup("b1")
	h.cancel()
	h.stop <- syscall.SIGTERM
	if code := h.wait(); code != 143 {
		t.Fatalf("exit code %d, want 143 from the SIGTERM; output:\n%s", code, h.output.String())
	}
}

// Every start records the software the image runs, replacing a marker a
// restored backup brought along.
func TestSoftwareMarker(t *testing.T) {
	h := newHarness(t, strings.Replace(vanillaServer, `"Vanilla", "version": "26.3"`, `"NeoForge", "version": "1.21.1"`, 1))
	ri, _ := json.Marshal(config.RuntimeInfo{Type: "NeoForge", Version: "1.21.1", JavaMajor: 21, DataVersion: 3955,
		ServerJar: "/opt/qumine/server.jar", LoaderVersion: "21.1.268", ArgFile: "/opt/qumine/loader/args.txt"})
	if err := os.WriteFile(h.opts.Paths.RuntimeInfo, ri, 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(h.dataDir, datadir.SoftwareMarker)
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte(`{"type":"Fabric","version":"1.21.1","loaderVersion":"0.16.10"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.waitReady()
	var got map[string]string
	if data, err := os.ReadFile(marker); err != nil || json.Unmarshal(data, &got) != nil {
		t.Fatalf("marker: %s %v", data, err)
	}
	if want := map[string]string{"type": "NeoForge", "version": "1.21.1", "loaderVersion": "21.1.268"}; !maps.Equal(got, want) {
		t.Errorf("marker = %v, want %v", got, want)
	}
	h.cancel()
	if code := h.wait(); code != 0 {
		t.Fatalf("exit code %d", code)
	}
}

func TestStartFailures(t *testing.T) {
	for _, c := range []struct {
		name, server, reason string
	}{
		{"unknown world policy", strings.Replace(paperServer, "{", `{"worldPolicy":"Existing",`, 1), "InvalidConfig: server.worldPolicy"},
		{"addon checksum", strings.Replace(paperServer, "ADDON_SUM", "sha256:"+strings.Repeat("0", 64), 1), "AddonChecksumMismatch: "},
		// The harness serves the same bytes for every URL, not a jar.
		{"mod not a jar", strings.NewReplacer(`"Paper"`, `"Fabric"`, `"Plugin"`, `"Mod"`, `"V2"`, `"None"`).Replace(paperServer), "AddonIncompatible: "},
		{"EULA not accepted", `{"eulaAccepted":false,"software":{"type":"Vanilla","version":"26.3"},"game":{"maxPlayers":5},"jvm":{"garbageCollector":"G1","heapPercentage":75},"timeZone":"UTC","proxyProtocol":"None"}`, "InvalidConfig: "},
		// Without the lists Operator set, the server would be open.
		{"access file missing", paperServer, "InvalidConfig: the access file"},
		{"server gives up with exit code 0", paperServer, "ServerExited: the server stopped before it accepted players (exit code 0)\nlast output:\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, c.server)
			if c.name == "access file missing" {
				h.opts.Paths.Access, h.opts.Paths.AccessNamed = h.access+".gone", true
			}
			if c.name == "server gives up with exit code 0" {
				t.Setenv("FAKE_START_FAILS", "1")
			}
			h.start()
			if code := h.wait(); code != 1 {
				t.Fatalf("exit code %d", code)
			}
			msg, _ := os.ReadFile(h.opts.Paths.Termination)
			if !strings.HasPrefix(string(msg), c.reason) {
				t.Errorf("termination message = %q", msg)
			}
			if c.name == "mod not a jar" && !strings.Contains(string(msg), "jar files for Fabric") {
				t.Errorf("termination message = %q, want the server's loader", msg)
			}
			if c.name == "server gives up with exit code 0" && !strings.Contains(string(msg), "Failed to start the minecraft server") {
				t.Errorf("termination message = %q, want the server's last lines", msg)
			}
			if c.name == "EULA not accepted" {
				if _, err := os.Stat(filepath.Join(h.dataDir, "eula.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("eula.txt written: %v", err)
				}
			}
		})
	}
}

// Being ready once settles what a server's libraries are.
func TestReadyServerKeepsItsLibraries(t *testing.T) {
	h := newHarness(t, vanillaServer)
	journal := filepath.Join(h.dataDir, ".qumine/libraries.json")
	if err := os.MkdirAll(filepath.Dir(journal), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte(`{"for":"a pack"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.waitReady()
	if b, _ := os.ReadFile(journal); !strings.Contains(string(b), `"done": true`) {
		t.Errorf("journal = %s", b)
	}
	h.cancel()
	h.wait()
}

// A stop that somebody asked for is no failure, also before the server is ready.
func TestStopCommandWhileStarting(t *testing.T) {
	h := newHarness(t, vanillaServer)
	t.Setenv("FAKE_START_FAILS", "asked")
	h.start()
	h.waitOutput("Loading")
	if code, _ := h.request("POST", "/v1/console", agentv1.ConsoleRequest{Command: "stop"}); code != 204 {
		t.Fatalf("console %d", code)
	}
	if code := h.wait(); code != 0 {
		t.Fatalf("exit code %d after stop", code)
	}
	if msg, _ := os.ReadFile(h.opts.Paths.Termination); len(msg) != 0 {
		t.Errorf("termination message = %q", msg)
	}
}

// A symbolic link for the state directory takes the file API's guard
// elsewhere ("PUT .qumine/restoring" would pass), so neither the server
// nor the file manager starts on one.
func TestStateDirLinkRefused(t *testing.T) {
	for _, c := range []struct {
		name  string
		start func(context.Context, Options) int
	}{
		{"run", Run},
		{"serve", Serve},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, vanillaServer)
			if err := os.Mkdir(filepath.Join(h.dataDir, "state2"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("state2", filepath.Join(h.dataDir, ".qumine")); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() { h.done <- c.start(ctx, h.opts) }()
			if code := h.wait(); code != 1 {
				t.Fatalf("exit code %d", code)
			}
			if !strings.Contains(h.logs.String(), ".qumine is a symbolic link") {
				t.Errorf("agent log:\n%s", h.logs.String())
			}
		})
	}
}

func TestWorldPolicyRestart(t *testing.T) {
	dir := t.TempDir()
	for _, step := range []struct {
		policy  string
		blocked bool
	}{
		{"RequireExisting", true},
		{"RequireNew", false},
		{"RequireNew", true},
		{"RequireExisting", false},
	} {
		h := newHarness(t, strings.Replace(paperServer, "{", `{"worldPolicy":"`+step.policy+`",`, 1))
		h.dataDir, h.opts.Paths.Data = dir, dir
		if step.blocked {
			report, err := inspect(t.Context(), h.opts.Paths, "", "", h.opts.Downloader, false)
			if err != nil || report.WorldChecked {
				t.Fatalf("volume-free check: %+v, %v", report, err)
			}
			_, err = inspect(t.Context(), h.opts.Paths, "", dir, h.opts.Downloader, false)
			if err == nil || !strings.Contains(err.Error(), step.policy) {
				t.Fatalf("check --data with %s: %v", step.policy, err)
			}
			h.start()
			if h.wait() != 1 {
				t.Fatalf("%s allowed startup", step.policy)
			}
			msg, _ := os.ReadFile(h.opts.Paths.Termination)
			if string(msg) != err.Error() {
				t.Fatalf("startup failure %q differs from check %q", msg, err)
			}
			if step.policy == "RequireExisting" {
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
					t.Fatalf("failed startup changed empty volume: %v, %v", entries, err)
				}
			}
			continue
		}
		h.start()
		h.waitReady()
		h.cancel()
		if code := h.wait(); code != 0 {
			t.Fatalf("%s exit %d", step.policy, code)
		}
	}
}

func TestBootstrapArchive(t *testing.T) {
	// An archive of a server folder ("MyServer/...") with a world.
	var buf bytes.Buffer
	zw, _ := zstd.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	add := func(name string, body []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(body)), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	add("MyServer/server.properties", []byte("motd=imported\nlevel-name=world\n"))
	add("MyServer/world/level.dat", levelDat(t))
	tw.Close()
	zw.Close()
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	source := &runtimev1.Bootstrap{Archive: &runtimev1.Archive{
		URL: "https://files.example/a.tar.zst?sig=x", Checksum: "sha256:" + hex.EncodeToString(sum[:])}}
	dataDir := t.TempDir()
	dl := &fetch.Downloader{Client: srv.Client()}
	log := slog.New(slog.DiscardHandler)
	if err := bootstrap(t.Context(), openDir(t, dataDir), source, dl, log); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dataDir, "server.properties")); !strings.Contains(string(b), "motd=imported") {
		t.Fatalf("server.properties = %s", b)
	}
	if err := world.CheckPolicy(dataDir, runtimev1.SoftwarePaper, runtimev1.WorldPolicyRequireExisting); err != nil {
		t.Fatalf("restored world: %v", err)
	}
	// Applied once: not again after the world was deleted.
	if err := os.RemoveAll(filepath.Join(dataDir, "world")); err != nil {
		t.Fatal(err)
	}
	if err := bootstrap(t.Context(), openDir(t, dataDir), source, dl, log); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "world/level.dat")); err == nil {
		t.Error("bootstrap applied twice")
	}
	// Killed mid-extraction, after level.dat: the restore's sentinel makes
	// the next start extract again.
	killed := t.TempDir()
	for _, p := range []string{".qumine/restoring", "world/level.dat"} {
		if err := os.MkdirAll(filepath.Join(killed, filepath.Dir(p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(killed, p), levelDat(t), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := world.CheckPolicy(killed, runtimev1.SoftwarePaper, runtimev1.WorldPolicyRequireExisting); err == nil || !strings.Contains(err.Error(), "unfinished restore") {
		t.Fatalf("partial restore: %v", err)
	}
	if err := bootstrap(t.Context(), openDir(t, killed), source, dl, log); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(killed, "server.properties")); !strings.Contains(string(b), "motd=imported") {
		t.Errorf("server.properties after a killed bootstrap = %s", b)
	}
}

// A failed bootstrap clears the data directory, so file writes wait for
// it to succeed. Status stays available meanwhile.
func TestFilesWaitForTheBootstrap(t *testing.T) {
	var buf bytes.Buffer
	zw, _ := zstd.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	level := make([]byte, 16) // fails inspection
	if err := tw.WriteHeader(&tar.Header{Name: "world/level.dat", Size: int64(len(level)), Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(level); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	zw.Close()
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	requested, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(requested) })
		<-release
		_, _ = w.Write(archive)
	}))
	h := newHarness(t, `{"software":{"type":"Vanilla","version":"26.3"},"game":{"maxPlayers":5},"jvm":{"garbageCollector":"G1","heapPercentage":75},"timeZone":"UTC","proxyProtocol":"None",
		"bootstrap":{"archive":{"url":"https://files.example/a.tar.zst","checksum":"sha256:`+hex.EncodeToString(sum[:])+`"}}}`)
	h.opts.Downloader = fetch.Downloader{Client: srv.Client()}
	h.start()
	select {
	case <-requested:
	case <-time.After(bound):
		t.Fatalf("no download; agent log:\n%s", h.logs.String())
	}
	put, _ := h.request("PUT", "/v1/files/notes.txt", "keep me")
	if code, body := h.request("GET", "/v1/status", nil); code != 200 || !strings.Contains(string(body), string(agentv1.StateStarting)) {
		t.Errorf("status during the bootstrap: %d %s", code, body)
	}
	close(release)
	if code := h.wait(); code != 1 {
		t.Fatalf("exit code %d", code)
	}
	if put != 409 {
		t.Errorf("PUT during the bootstrap = %d, want 409", put)
	}
}

// failOnce fails the first lookup, like Mojang's API at a bad moment.
type failOnce struct {
	accounts
	failed atomic.Bool
}

func (f *failOnce) Resolve(ctx context.Context, name string) (string, error) {
	if f.failed.CompareAndSwap(false, true) {
		return "", errors.New("profile lookup: HTTP 429")
	}
	return f.accounts.Resolve(ctx, name)
}

// A lookup that failed at start is retried like a live one, not left for
// the next change or start.
func TestStartRetriesAFailedLookup(t *testing.T) {
	h := newHarness(t, vanillaServer)
	if err := os.WriteFile(h.access, []byte(`{"allowlist":{"enabled":true,"players":[{"name":"jeb_"}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h.opts.Resolver = &failOnce{accounts: h.opts.Resolver.(accounts)}
	h.start()
	h.waitOutput("command: whitelist reload")
	if b, err := os.ReadFile(filepath.Join(h.dataDir, "whitelist.json")); !bytes.Contains(b, []byte("853c80ef-3c37-49fd-aa49-938b674adae6")) {
		t.Errorf("whitelist.json = %s %v", b, err)
	}
	h.cancel()
	if code := h.wait(); code != 0 {
		t.Fatalf("exit code %d", code)
	}
}

// The latest valid access file is applied until it fully succeeds, also
// while the file is invalid and when it goes back to the last applied
// bytes after a partial failure. Retries back off; a change is applied at
// once.
func TestWatchAccessReconcilesUntilApplied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			on  = `{"allowlist":{"enabled":true}}`
			off = `{"allowlist":{"enabled":false}}`
		)
		path := filepath.Join(t.TempDir(), "access.json")
		write := func(content string) {
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		write(off)
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		var calls []string
		done := make(chan struct{})
		go func() {
			defer close(done)
			watchAccess(ctx, path, true, []byte(on), nil, time.Second, slog.New(slog.DiscardHandler), func(a *runtimev1.Access) error {
				if !a.Allowlist.Enabled {
					calls = append(calls, fmt.Sprint("off@", time.Since(start)))
					return errors.New("whitelist off: write timeout")
				}
				calls = append(calls, fmt.Sprint("on@", time.Since(start)))
				return nil
			})
		}()
		synctest.Sleep(2500 * time.Millisecond) // failed, retried after 1s, failed
		write("{")
		synctest.Sleep(2 * time.Second) // invalid: the latest valid file again, 2s later
		write(on)
		synctest.Sleep(10 * time.Second) // back to the bytes applied before, at once
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(10 * time.Second) // gone: the lists stay
		cancel()
		<-done
		if got, want := strings.Join(calls, ","), "off@1s,off@2s,off@4s,on@5s"; got != want {
			t.Errorf("applied %s, want %s", got, want)
		}
	})
}

func TestServeNoServer(t *testing.T) {
	h := newHarness(t, vanillaServer)
	if err := os.WriteFile(filepath.Join(h.dataDir, "server.properties"), []byte("motd=x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	go func() { done <- Serve(ctx, h.opts) }()
	h.waitLog("agent API listening")
	if _, body := h.request("GET", "/v1/status", nil); !strings.Contains(string(body), `"state":"Stopped"`) {
		t.Errorf("status = %s", body)
	}
	if h.ready() {
		t.Error("readyz must fail without a server")
	}
	if code, _ := h.request("POST", "/v1/console", agentv1.ConsoleRequest{Command: "say x"}); code != 409 {
		t.Errorf("console = %d", code)
	}
	if code, _ := h.request("POST", "/v1/backups", agentv1.BackupRequest{ID: "x"}); code != 409 {
		t.Errorf("backup = %d", code)
	}
	if code, body := h.request("GET", "/v1/files/server.properties", nil); code != 200 || string(body) != "motd=x\n" {
		t.Errorf("files = %d %s", code, body)
	}
	// A killed restore's partial data, which the next start clears.
	if err := os.MkdirAll(filepath.Join(h.dataDir, ".qumine"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dataDir, ".qumine/restoring"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.request("PUT", "/v1/files/notes.txt", "lost at the next start"); code != 409 {
		t.Errorf("PUT during an unfinished restore = %d, want 409", code)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Errorf("exit %d", code)
	}
}

// Pumpkin worlds have no data version, so the marker of the last start is
// what keeps an older game away from them.
func TestPumpkinDowngrade(t *testing.T) {
	d := openDir(t, t.TempDir())
	check := func(version string) error {
		return checkNativeWorld(d, &config.RuntimeInfo{Type: runtimev1.SoftwarePumpkin, Version: version})
	}
	if err := d.SaveState("software.json", softwareMarker{Type: runtimev1.SoftwarePumpkin, Version: "26.10"}); err != nil {
		t.Fatal(err)
	}
	if err := check("26.4"); err != nil {
		t.Fatalf("without a world: %v", err)
	}
	if err := d.WriteFile("world/level.dat", []byte("level"), 0o644); err != nil {
		t.Fatal(err)
	}
	if check("26.4") == nil || check("26.10") != nil || check("26.11") != nil {
		t.Fatalf("26.4: %v, 26.10: %v, 26.11: %v", check("26.4"), check("26.10"), check("26.11"))
	}
}

// Java worlds have none before 1.9.
func TestUndatedWorldDowngrade(t *testing.T) {
	for _, tc := range []struct {
		world, last, next string
		dataVersion       int32
		ok                bool
	}{
		{"level.dat", "1.7.10", "1.6.4", 0, false},
		{"level.dat_old", "1.7.10", "1.6.4", 0, false}, // all that a crash left
		{"region/r.0.0.mca", "1.7.10", "1.6.4", 0, false},
		{"datapacks/a.zip", "1.7.10", "1.6.4", 0, true}, // no world yet
		{"level.dat", "1.10.2", "1.9.4", 0, false},
		{"level.dat", "1.8.9", "1.8.8", 0, true}, // Paper only has 1.8.8
		{"level.dat", "1.6.4", "1.7.10", 0, true},
		{"level.dat", "1.10.2", "1.9.4", 512, true}, // CheckUpgrade compares it
		{"level.dat", "", "1.6.4", 0, true},
	} {
		d := openDir(t, t.TempDir())
		if err := d.WriteFile("world/"+tc.world, []byte("level"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := d.SaveState("software.json", softwareMarker{Type: runtimev1.SoftwareVanilla, Version: tc.last}); err != nil {
			t.Fatal(err)
		}
		err := checkUndatedWorld(d, &config.RuntimeInfo{Type: runtimev1.SoftwarePaper, Version: tc.next}, tc.dataVersion)
		if (err == nil) != tc.ok {
			t.Errorf("%s of %s with %s: %v", tc.world, tc.last, tc.next, err)
		}
	}
}

// Forge before 1.14 asks at startup whether a removed mod's blocks may go, and
// takes the answers, and a stop, only with a slash.
func TestOldForgePrompt(t *testing.T) {
	for _, tc := range []struct {
		typ           runtimev1.SoftwareType
		version       string
		command, want string
	}{
		{runtimev1.SoftwareForge, "1.12.2", "fml confirm", "/fml confirm"}, {runtimev1.SoftwareForge, "1.8", "FML cancel ", "/FML cancel"},
		{runtimev1.SoftwareForge, "1.13.2", "stop", "/stop"}, {runtimev1.SoftwareForge, "1.12.2", "say stop", "say stop"},
		{runtimev1.SoftwareForge, "1.14.4", "stop", "stop"}, {runtimev1.SoftwareForge, "26.3", "stop", "stop"}, {runtimev1.SoftwarePaper, "1.12.2", "stop", "stop"},
	} {
		spec := launchSpec(Options{Log: slog.New(slog.DiscardHandler)}, &runtimev1.Config{}, &config.RuntimeInfo{Type: tc.typ, Version: tc.version, JavaMajor: 8, ServerJar: "/server.jar"}, 0)
		got := tc.command
		if spec.Rewrite != nil {
			got = spec.Rewrite(got)
		}
		if got != tc.want {
			t.Errorf("%s %s: %q became %q", tc.typ, tc.version, tc.command, got)
		}
	}
}
