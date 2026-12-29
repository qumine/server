//go:build smoke

// Package smoke checks what only the real images can show: PID 1, the
// read-only root, the real game's console, saves and PROXY handling, the
// Jobs, and on modded Java servers the loader with a mod and a modpack.
// See docs/development.md for the required images and explicit EULA opt-in.
package smoke

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/archive"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/fakes3"
	"github.com/qumine/server/ping"
)

const token = "smoke-test-token"

func images(t *testing.T) map[string]string {
	spec := os.Getenv("SMOKE_IMAGES")
	if spec == "" {
		t.Skip("SMOKE_IMAGES is not set")
	}
	if os.Getenv("ACCEPT_MINECRAFT_EULA") != "true" {
		t.Fatal("Review https://aka.ms/MinecraftEULA and set ACCEPT_MINECRAFT_EULA=true if you accept it")
	}
	out := map[string]string{}
	for kv := range strings.SplitSeq(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if !ok {
			t.Fatalf("bad SMOKE_IMAGES entry %q", kv)
		}
		out[k] = v
	}
	return out
}

func TestImages(t *testing.T) {
	for sw, image := range images(t) {
		t.Run(sw, func(t *testing.T) { runImage(t, sw, image) })
	}
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func mkdir(t *testing.T, parts ...string) string {
	t.Helper()
	p := filepath.Join(parts...)
	if err := os.MkdirAll(p, 0o777); err != nil {
		t.Fatal(err)
	}
	// The container runs as UID 10001 and must write to this host directory.
	if err := os.Chmod(p, 0o777); err != nil {
		t.Fatal(err)
	}
	return p
}

type server struct {
	t         *testing.T
	name      string
	api, game string
}

// startServer starts image with the run directory dir and the data
// directory dataDir; opts are extra docker run options.
func startServer(t *testing.T, image, name, dir, dataDir string, opts ...string) *server {
	t.Helper()
	name += "-" + strings.ToLower(rand.Text()[:10])
	runArgs := append([]string{}, "run", "-d", "--name", name,
		"--read-only", "--tmpfs", "/tmp:rw,exec,nosuid,size=1g", "--cpus", "3", "--memory", "4g", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--add-host", "host.docker.internal:host-gateway",
		"-p", "127.0.0.1::25565", "-p", "127.0.0.1::8080",
		"-v", dataDir+":/data",
		"-v", filepath.Join(dir, "config")+":/etc/qumine/config:ro",
		"-v", filepath.Join(dir, "access")+":/etc/qumine/access:ro",
		"-v", filepath.Join(dir, "agent")+":/etc/qumine/agent:ro",
		"-e", "QUMINE_CONFIG=/etc/qumine/config/config.json",
		"-e", "QUMINE_ACCESS=/etc/qumine/access/access.json",
		"-e", "QUMINE_DATA=/data",
		"-e", "QUMINE_AGENT_TOKEN_FILE=/etc/qumine/agent/token",
		"-e", "TZ=UTC")
	if proxy := os.Getenv("QUMINE_DOWNLOAD_PROXY"); proxy != "" {
		runArgs = append(runArgs, "-e", "QUMINE_DOWNLOAD_PROXY="+proxy)
	}
	runArgs = append(append(runArgs, opts...), image)
	docker(t, runArgs...)
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := exec.Command("docker", "logs", "--tail", "80", name).CombinedOutput()
			t.Logf("container logs:\n%s", out)
		}
		_ = exec.Command("docker", "rm", "-f", name).Run()
	})
	port := func(p string) string {
		out := docker(t, "port", name, p)
		return strings.Split(out, "\n")[0]
	}
	return &server{t: t, name: name, api: "http://" + port("8080"), game: port("25565")}
}

func (s *server) request(method, path string, body any) (int, []byte) {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, s.api+path, r)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (s *server) waitReady(timeout time.Duration) time.Duration {
	s.t.Helper()
	start := time.Now()
	for time.Since(start) < timeout {
		resp, err := http.Get(s.api + "/readyz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return time.Since(start)
			}
		}
		if out, _ := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", s.name).Output(); strings.TrimSpace(string(out)) == "false" {
			s.t.Fatalf("container exited before it was ready")
		}
		time.Sleep(time.Second)
	}
	s.t.Fatalf("not ready after %s", timeout)
	return 0
}

func (s *server) logs(tail int) string {
	_, b := s.request("GET", "/v1/logs?tail="+strconv.Itoa(tail), nil)
	return string(b)
}

func runImage(t *testing.T, key, image string) {
	sw, version, ok := strings.Cut(key, ":")
	if !ok || version == "" {
		t.Fatalf("SMOKE_IMAGES must specify software:version=image, got %q", key)
	}
	var pins dist.Releases
	// Docker emits platform warnings on stderr when testing Bedrock on ARM.
	raw, err := exec.Command("docker", "run", "--rm", "--entrypoint", "cat", image, "/opt/qumine/versions.json").Output()
	if err != nil {
		t.Fatalf("read %s release pins: %v", image, err)
	}
	if err := json.Unmarshal(raw, &pins); err != nil {
		t.Fatal(err)
	}
	pin, err := pins.Lookup(dist.Software(sw), version)
	if err != nil {
		t.Fatal(err)
	}
	typ := string(pin.Software.Type())

	base := t.TempDir()
	dir := mkdir(t, base, "run")
	dataDir := mkdir(t, base, "data")
	if os.Getenv("SMOKE_START_ONLY") == "true" || pin.Runtime() == "native" {
		checkRestart(t, pin, image, dir, dataDir)
		return
	}
	// Only Paper and its forks have a PROXY protocol setting, since 1.18.2.
	proxy := (runtimev1.Software{Type: pin.Software.Type(), Version: version}).SupportsProxyV2()
	proxyProtocol := "None"
	if proxy {
		proxyProtocol = "V2"
	}
	// On a loader: a mod and a modpack from a local https server, which
	// the containers trust through SSL_CERT_FILE.
	var mods *loaderSetup
	var opts []string
	extra := ""
	// Forge before 1.13 only loads mods with code, which the test has none of.
	if pin.Software.IsLoader() && pin.JavaMajor > 8 {
		mods = setupLoader(t, typ, version, pin.LoaderVersion)
		extra, opts = mods.config, mods.runOpts
	}
	cfg := fmt.Sprintf(`{"runtime":{"type":%q,"version":%q},"server":{"eulaAccepted":true,"software":{"type":%q,"version":%q},
		"game":{"motd":"QuMine smoke §a%s","maxPlayers":12,"difficulty":"Normal"},
		"properties":[{"name":"spawn-protection","value":"0"},{"name":"view-distance","value":"4"}],
		"jvm":{"garbageCollector":"G1","heapPercentage":60},"timeZone":"UTC","proxyProtocol":%q%s,
		"bootstrap":{"newWorld":{"seed":"20261205"}}},"pod":{"memory":"2Gi"}}`, typ, version, typ, version, sw, proxyProtocol, extra)
	if err := os.WriteFile(filepath.Join(mkdir(t, dir, "config"), "config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mkdir(t, dir, "access"), "access.json"), []byte(`{"operators":[{"uuid":"069a79f4-44e9-4726-a5be-fca90e38aaf5","name":"Notch","level":4}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(mkdir(t, dir, "agent"), "token"), []byte(token+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if mods != nil {
		// Exercise the same command, image and manifest as the Helm and
		// operator upgrade Jobs, with no game volume or agent token.
		args := []string{"run", "--rm", "--read-only", "--cap-drop", "ALL", "--tmpfs", "/tmp:rw,nosuid,size=1g", "--add-host", "host.docker.internal:host-gateway", "-v", filepath.Join(dir, "config") + ":/etc/qumine/config:ro"}
		args = append(args, opts...)
		report := docker(t, append(args, image, "check", "--termination-log=/tmp/result")...)
		if !strings.Contains(report, `"worldChecked":false`) || !strings.Contains(report, `"serverFiles":1`) {
			t.Fatalf("unexpected check result %s", report)
		}
	}
	s3 := newHostS3(t)
	opts = append(opts, "-e", "QUMINE_BACKUP_ORIGIN="+s3.origin())
	srv := startServer(t, image, "qumine-smoke-"+sw, dir, dataDir, opts...)
	took := srv.waitReady(5 * time.Minute)
	t.Logf("%s ready after %s", sw, took.Round(time.Second))
	if mods != nil {
		mods.checkInstalled(t, srv, dataDir)
	}

	// Status ping on the game port, as the gateway would (with PROXY v2).
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	var st *ping.Status
	if dist.CompareVersions(version, "1.7") < 0 {
		st, err = ping.Legacy(ctx, srv.game, dist.CompareVersions(version, "1.4") >= 0)
	} else {
		st, err = ping.Ping(ctx, srv.game, proxy)
	}
	cancel()
	if err != nil {
		t.Fatalf("status ping: %v", err)
	}
	if st.Players.Max != 12 {
		t.Errorf("max players = %d", st.Players.Max)
	}
	t.Logf("game port answers: %s (protocol %d), %d/%d players", st.Version.Name, st.Version.Protocol, st.Players.Online, st.Players.Max)
	if proxy {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if _, err := ping.Ping(ctx, srv.game, false); err == nil {
			t.Error("the server answered a ping without PROXY header; proxy-protocol is not enabled")
		}
		cancel()
	}

	// A live access change, written like kubelet updates a ConfigMap
	// volume (the file is replaced, never edited in place).
	accessFile := filepath.Join(dir, "access", "access.json")
	if err := os.WriteFile(accessFile+".new", []byte(`{"allowlist":{"enabled":true,"players":[{"name":"jeb_","uuid":"853c80ef-3c37-49fd-aa49-938b674adae6"}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(accessFile+".new", accessFile); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		logs := srv.logs(200)
		// The wording since 1.13, before it, and of Paper 1.7.10.
		if containsAny(logs, "Whitelist is now turned on", "Turned on the whitelist", "Turned on white-listing") &&
			containsAny(logs, "Reloaded the whitelist", "Reloaded white-list") &&
			containsAny(logs, "Notch no longer a server operator", "De-opped Notch", "De-opped §rNotch", "De-opped §fNotch") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("access change not applied:\n%s", logs)
		}
		time.Sleep(time.Second)
	}
	t.Logf("live access change applied (whitelist reload/on, deop)")

	// Live backup through a fake S3 on the host. Folia has no save-all, so
	// the agent must refuse to archive a world it cannot flush.
	live := sw != "folia"
	breq := agentv1.BackupRequest{ID: "smoke-" + sw, Upload: agentv1.Upload{PartURLs: s3.partURLs(400), PartSize: 5 << 20, MaxBytes: 2 << 30}}
	if code, body := srv.request("POST", "/v1/backups", breq); code != 202 {
		t.Fatalf("backup %d %s", code, body)
	}
	var op agentv1.BackupOperation
	deadline = time.Now().Add(5 * time.Minute)
	for {
		_, body := srv.request("GET", "/v1/backups/"+breq.ID, nil)
		if err := json.Unmarshal(body, &op); err != nil {
			t.Fatal(err)
		}
		if op.Phase != agentv1.PhaseRunning || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Second)
	}
	var archive []byte
	if live {
		if op.Phase != agentv1.PhaseSucceeded {
			t.Fatalf("backup = %+v", op)
		}
		archive = s3.fake.Object(t)
		checkArchive(t, archive, op)
		if mods != nil {
			mods.checkArchive(t, archive, dataDir)
		}
		t.Logf("live backup: %d bytes in %d parts", op.SizeBytes, op.Parts)
	} else {
		if op.Phase != agentv1.PhaseFailed || !strings.Contains(op.Message, "no save-all") || s3.fake.PutCount() != 0 {
			t.Fatalf("live backup on %s = %+v (%d uploads), want a failure without upload", sw, op, s3.fake.PutCount())
		}
		t.Logf("live backup refused: %s", op.Message)
	}
	logs := srv.logs(400)
	for off, on := range map[string]string{
		"Automatic saving is now disabled": "Automatic saving is now enabled",
		"Turned off world auto-saving":     "Turned on world auto-saving",
		"Disabled level saving":            "Enabled level saving",
	} {
		if strings.LastIndex(logs, off) > strings.LastIndex(logs, on) {
			t.Error("saving was left off after the backup")
		}
	}

	if mods != nil {
		// A console stop: the server stops, and the agent exits with its code.
		srv.consoleStop(2 * time.Minute)
	} else {
		// SIGTERM: the agent sends "stop" and exits with the server's code.
		docker(t, "stop", "-t", "120", srv.name)
		if code := docker(t, "inspect", "-f", "{{.State.ExitCode}}", srv.name); code != "0" {
			t.Fatalf("exit code %s after SIGTERM", code)
		}
		t.Logf("SIGTERM: clean stop, exit code 0")
	}

	// Back up the stopped volume with the backup Job.
	s3job := newHostS3(t)
	jobDir := mkdir(t, base, "job")
	outDir := mkdir(t, base, "out")
	jreq := agentv1.BackupRequest{ID: "job-" + sw, Upload: agentv1.Upload{PartURLs: s3job.partURLs(400), PartSize: 5 << 20, MaxBytes: 2 << 30}}
	res := runJob(t, image, dataDir, jobDir, outDir, "", agentv1.JobRequest{Backup: &jreq})
	if res.Phase != agentv1.PhaseSucceeded || res.Backup == nil {
		t.Fatalf("backup job = %+v", res)
	}
	jobArchive := s3job.fake.Object(t)
	checkArchive(t, jobArchive, *res.Backup)
	t.Logf("backup job on the stopped volume: %d bytes in %d parts", res.Backup.SizeBytes, res.Backup.Parts)
	if !live {
		archive, op = jobArchive, *res.Backup
	}

	// Restore the archive with the restore Job into an empty directory.
	restored := mkdir(t, base, "restored")
	mkdir(t, restored, "lost+found")
	files := newTLSServer(t)
	files.put("/archive.tar.zst", archive)
	res = runJob(t, image, restored, jobDir, outDir, files.ca, agentv1.JobRequest{Restore: &agentv1.RestoreRequest{
		URL: files.url + "/archive.tar.zst?X-Amz-Signature=x", Checksum: "sha256:" + op.SHA256, MaxBytes: 2 << 30}})
	if res.Phase != agentv1.PhaseSucceeded || res.Restore == nil {
		t.Fatalf("restore job = %+v", res)
	}
	wantSW := map[string]string{"Vanilla": "Vanilla", "Paper": "Paper", "Purpur": "Paper", "Leaf": "Paper", "Quilt": "Quilt", "Folia": "Paper", "Forge": "Forge", "Fabric": "Fabric", "NeoForge": "NeoForge"}[typ]
	// Worlds have a data version since 1.9.
	if res.Restore.World.SoftwareType != wantSW || (res.Restore.World.DataVersion > 0) != (dist.CompareVersions(version, "1.9") >= 0) {
		t.Errorf("restored world = %+v", res.Restore.World)
	}
	t.Logf("restore job: %+v", *res.Restore)

	// The restored data starts.
	srv2 := startServer(t, image, "qumine-smoke-restored-"+sw, dir, restored, opts...)
	took = srv2.waitReady(5 * time.Minute)
	if strings.Contains(srv2.logs(400), "No existing world data, creating new world") {
		t.Error("the restored server generated a new world")
	}
	if mods != nil {
		mods.checkLoaded(t, srv2)
	}
	t.Logf("restored server ready after %s", took.Round(time.Second))
	docker(t, "stop", "-t", "120", srv2.name)
	if code := docker(t, "inspect", "-f", "{{.State.ExitCode}}", srv2.name); code != "0" {
		t.Errorf("restored server exit code %s", code)
	}
}

func containsAny(s string, subs ...string) bool {
	return slices.ContainsFunc(subs, func(a string) bool { return strings.Contains(s, a) })
}

func checkArchive(t *testing.T, archive []byte, op agentv1.BackupOperation) {
	t.Helper()
	sum := sha256.Sum256(archive)
	if op.SHA256 != hex.EncodeToString(sum[:]) || op.SizeBytes != int64(len(archive)) {
		t.Errorf("operation %+v does not match the uploaded %d bytes", op, len(archive))
	}
	names := tarNames(t, archive)
	if strings.Contains(names, "cache/qumine-runtime") {
		t.Error("runtime cache leaked into the backup")
	}
	if !strings.Contains(names, "\nworld/level.dat\n") {
		t.Error("archive lacks world/level.dat")
	}
}

func runJob(t *testing.T, image, dataDir, jobDir, outDir, caFile string, req agentv1.JobRequest) agentv1.JobResult {
	t.Helper()
	data, _ := json.Marshal(req)
	if err := os.WriteFile(filepath.Join(jobDir, "request.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	// Match the file Kubernetes supplies, including on a repeated job.
	termination := filepath.Join(outDir, "termination-log")
	if err := os.WriteFile(termination, nil, 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(termination, 0666); err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "--rm", "--read-only", "--tmpfs", "/tmp", "--cap-drop", "ALL",
		"--add-host", "host.docker.internal:host-gateway",
		"-v", dataDir + ":/data", "-v", jobDir + ":/etc/qumine/job:ro", "-v", outDir + ":/out",
		"-e", "QUMINE_TERMINATION_LOG=/out/termination-log"}
	if caFile != "" {
		args = append(args, "-v", caFile+":/etc/qumine-test/ca.pem:ro", "-e", "SSL_CERT_FILE=/etc/qumine-test/ca.pem")
	}
	if req.Backup != nil {
		origin, err := url.Parse(req.Backup.Upload.PartURLs[0])
		if err != nil {
			t.Fatal(err)
		}
		args = append(args, "-e", "QUMINE_BACKUP_ORIGIN="+origin.Scheme+"://"+origin.Host)
	}
	out, err := exec.Command("docker", append(args, image, "job")...).CombinedOutput()
	resData, _ := os.ReadFile(filepath.Join(outDir, "termination-log"))
	var res agentv1.JobResult
	if jerr := json.Unmarshal(resData, &res); jerr != nil || err != nil {
		t.Fatalf("job: %v, result %s (%v)\n%s", err, resData, jerr, out)
	}
	return res
}

func tarNames(t *testing.T, data []byte) string {
	t.Helper()
	zr, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	var b strings.Builder
	b.WriteString("\n")
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return b.String()
		}
		if err != nil {
			t.Fatalf("archive is not a valid tar.zst: %v", err)
		}
		b.WriteString(h.Name + "\n")
	}
}

type hostS3 struct {
	fake *fakes3.Server
	port int
}

// newHostS3 serves the fake S3 on all interfaces so containers reach it
// at host.docker.internal.
func newHostS3(t *testing.T) *hostS3 {
	f := fakes3.New(t)
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: f.Handler()}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			t.Error(err)
		}
	}()
	t.Cleanup(func() { srv.Close() })
	return &hostS3{fake: f, port: ln.Addr().(*net.TCPAddr).Port}
}

func (h *hostS3) origin() string { return fmt.Sprintf("http://host.docker.internal:%d", h.port) }

func (h *hostS3) partURLs(n int) []string {
	return h.fake.PartURLs(h.origin(), n)
}

// tlsServer serves files by path over https with a certificate for
// host.docker.internal, and 404 for any other path.
type tlsServer struct {
	url, ca string
	mu      sync.Mutex
	files   map[string][]byte
	gets    map[string]int
}

func (s *tlsServer) put(path string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path] = data
}

// requests returns how often path was asked for.
func (s *tlsServer) requests(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets[path]
}

func newTLSServer(t *testing.T) *tlsServer {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "smoke test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"host.docker.internal"}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	s := &tlsServer{url: fmt.Sprintf("https://host.docker.internal:%d", ln.Addr().(*net.TCPAddr).Port), ca: ca,
		files: map[string][]byte{}, gets: map[string]int{}}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		data, ok := s.files[r.URL.Path]
		s.gets[r.URL.Path]++
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}), TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	go func() {
		if err := srv.ServeTLS(ln, "", ""); err != nil && err != http.ErrServerClosed {
			t.Error(err)
		}
	}()
	t.Cleanup(func() { srv.Close() })
	return s
}

// Exercise the startup path without relying on Java-only console commands.
// A warm boot must work even when the download mirror is unavailable.
func checkRestart(t *testing.T, pin dist.Release, image, dir, data string) {
	sw := string(pin.Software.Type())
	cfg := fmt.Sprintf(`{"runtime":{"type":%q,"version":%q,"dataVersion":%d,"loaderVersion":%q},
        "server":{"eulaAccepted":true,"software":{"type":%q,"version":%q},"game":{"maxPlayers":12},
        "jvm":{"heapPercentage":70,"garbageCollector":"G1"},"timeZone":"UTC","proxyProtocol":"None"}}`,
		sw, pin.Version, pin.DataVersion, pin.LoaderVersion, sw, pin.Version)
	var packs *tlsServer
	boots := []string{"fresh", "cached"}
	if os.Getenv("SMOKE_DAMAGE_CACHE") == "true" {
		boots = append(boots, "damaged")
	}
	if pin.Software == dist.Bedrock {
		packs = newTLSServer(t)
		pack := bedrockAddon(t)
		packs.put("/pair.mcaddon", pack)
		cfg = strings.Replace(cfg, `"game":`, fmt.Sprintf(`"properties":[{"name":"content-log-console-output-enabled","value":"true"}],"bedrockPacks":[{"url":%q,"checksum":"sha256:%x"}],"game":`, packs.url+"/pair.mcaddon", sha256.Sum256(pack)), 1)
		boots = append(boots, "restored")
	}
	acc := "{}"
	if packs != nil {
		acc = `{"generation":1,"bedrock":{"operators":[{"xuid":"2535400000000001","name":"Good Player"}],"allowlist":{"enabled":true,"players":[{"name":"Sam"}]}}}`
	}
	for file, body := range map[string]string{"config/config.json": cfg, "access/access.json": acc, "agent/token": token} {
		path := filepath.Join(dir, file)
		mkdir(t, filepath.Dir(path))
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for i, boot := range boots {
		var opts []string
		if packs != nil {
			// Add the pack fixture's CA to Go's trust directory. BDS needs the
			// system CA bundle for Minecraft services and inherits SSL_CERT_FILE.
			opts = append(opts, "-v", packs.ca+":/etc/ssl/certs/qumine-smoke.pem:ro",
				"-p", "127.0.0.1::19132/tcp", "-p", "127.0.0.1::19132/udp")
		}
		switch boot {
		case "cached":
			opts = append(opts, "-e", "QUMINE_DOWNLOAD_PROXY=http://127.0.0.1:1")
		case "damaged":
			if err := os.Truncate(filepath.Join(data, "cache", "qumine-runtime"), 0); err != nil {
				t.Fatal(err)
			}
		case "restored":
			data = restoreOffline(t, data)
		}
		level := filepath.Join(data, "world")
		if packs != nil {
			level = filepath.Join(data, "worlds", "world")
		}
		marker := filepath.Join(level, "restart.txt")
		srv := startServer(t, image, "qumine-smoke-"+string(pin.Software), dir, data, opts...)
		srv.waitReady(5 * time.Minute)
		if i > 0 {
			if b, err := os.ReadFile(marker); err != nil || string(b) != "keep" {
				t.Fatalf("world marker was lost: %v", err)
			}
		}
		code, body := srv.request(http.MethodGet, agentv1.PathStatus, nil)
		var status agentv1.Status
		if code != 200 || json.Unmarshal(body, &status) != nil || status.Installation == nil || status.Installation.Phase != "Ready" {
			t.Fatalf("status after boot %d: %d %s", i+1, code, body)
		}
		ins := status.Installation
		t.Logf("%s boot: %+v", boot, *ins)
		switch boot {
		case "cached":
			if ins.Cache != "verified" || ins.Source != "cache" || ins.DownloadBytes != 0 || ins.Downloads != 0 {
				t.Error("warm startup did not use the cache")
			}
		default:
			want := "empty"
			if boot == "damaged" {
				want = "mismatch"
			}
			if ins.Downloads == 0 || ins.DownloadBytes == 0 || ins.Cache != want {
				t.Errorf("%s boot: expected cache %s and fresh runtime downloads", boot, want)
			}
		}
		if packs != nil {
			addr := docker(t, "port", srv.name, "19132/tcp")
			card, err := ping.Bedrock(t.Context(), addr)
			if err != nil || card.Players.Max != 12 {
				t.Fatalf("external server card: %+v %v", card, err)
			}
			logs := docker(t, "logs", srv.name)
			// BDS logs only its behavior stack. Check both world activation
			// files and the actual resource manifest served to clients.
			if !strings.Contains(logs, "Pack Stack - [00] QuMine data (id: "+behaviorID) {
				t.Error("BDS did not load the behavior pack")
			}
			if !strings.Contains(logs, "QuMine script loaded") {
				t.Error("BDS did not run the behavior pack's script")
			}
			for folder, id := range map[string]string{"behavior_packs": behaviorID, "resource_packs": resourcesID} {
				b, err := os.ReadFile(filepath.Join(level, "world_"+folder+".json"))
				var active []struct {
					ID      string `json:"pack_id"`
					Version [3]int `json:"version"`
				}
				if err != nil || json.Unmarshal(b, &active) != nil || len(active) != 1 || active[0].ID != id || active[0].Version != [3]int{1, 0, 0} {
					t.Fatalf("bad activation %s: %s (%v)", folder, b, err)
				}
				manifest := docker(t, "exec", srv.name, "cat", dist.RuntimeDir+"/"+folder+"/qumine-"+id+"/manifest.json")
				if !strings.Contains(manifest, id) {
					t.Fatalf("missing installed %s %s", folder, id)
				}
			}
			if got := packs.requests("/pair.mcaddon"); got != 1 {
				t.Fatalf("pack downloaded %d times, wanted once", got)
			}
		}
		if packs != nil && i == 0 {
			checkBedrockAccess(t, srv, dir)
		}
		docker(t, "stop", "-t", "120", srv.name)
		if code := docker(t, "inspect", "-f", "{{.State.ExitCode}}", srv.name); code != "0" {
			t.Fatalf("boot %d: exit %s", i+1, code)
		}
		if fi, err := os.Stat(filepath.Join(level, "level.dat")); err != nil || fi.Size() == 0 {
			t.Fatalf("missing world after boot %d: %v", i+1, err)
		}
		if i == 0 {
			if err := os.WriteFile(marker, []byte("keep"), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The server's own answers to an access change. Joining needs an account.
func checkBedrockAccess(t *testing.T, srv *server, dir string) {
	t.Helper()
	lists := func() *agentv1.BedrockAccessReport {
		var status agentv1.Status
		if code, body := srv.request(http.MethodGet, agentv1.PathStatus, nil); code != 200 || json.Unmarshal(body, &status) != nil || status.BedrockAccess == nil {
			t.Fatalf("status without Bedrock access: %d %s", code, body)
		}
		return status.BedrockAccess
	}
	if got := lists(); got.Generation != 1 || got.Error != "" || len(got.Operators) != 1 || len(got.Allowlist) != 2 {
		t.Fatalf("access before the start: %+v", got)
	}
	file := filepath.Join(dir, "access", "access.json")
	// Each switch also when it is set already, as after the start.
	for i, on := range []bool{true, false, false, true} {
		gen, want := int64(i+2), "Turned off the allowlist"
		if on {
			want = "Turned on the allowlist"
		}
		change := fmt.Sprintf(`{"generation":%d,"bedrock":{"allowlist":{"enabled":%t,"players":[{"name":"Ærø#1234"}]}}}`, gen, on)
		if err := os.WriteFile(file+".new", []byte(change), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(file+".new", file); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(40 * time.Second)
		for lists().Generation != gen {
			if time.Now().After(deadline) {
				t.Fatalf("generation %d not applied:\n%s", gen, srv.logs(60))
			}
			time.Sleep(500 * time.Millisecond)
		}
		if got := lists(); len(got.Operators) != 0 || len(got.Allowlist) != 1 || got.Allowlist[0].Name != "Ærø#1234" || !strings.Contains(srv.logs(100), want) {
			t.Fatalf("access after generation %d: %+v", gen, got)
		}
	}
}

const (
	resourcesID = "b569c414-d6b2-41dd-ac2a-528daa414d7f"
	behaviorID  = "3d71c8cc-954f-425b-a87c-1a68e531f1e1"
)

// A behavior pack with a script that requires its resource pack.
func bedrockAddon(t *testing.T) []byte {
	manifest := func(id, module, kind, more string) string {
		return fmt.Sprintf(`{"format_version":2,"header":{"name":"QuMine %s","description":"Smoke pack","uuid":%q,"version":[1,0,0],"min_engine_version":[1,21,0]},"modules":[{"type":%q,"uuid":%q,"version":[1,0,0]}%s}`, kind, id, kind, module, more)
	}
	rp := zipOf(t, map[string]string{"manifest.json": manifest(resourcesID, "c92cdfbc-3521-4ffc-a34b-d2efb95d7f62", "resources", "]"), "texts/en_US.lang": "qumine.test=hello\n"})
	bp := zipOf(t, map[string]string{"manifest.json": manifest(behaviorID, "a560e32d-8902-4236-b1b3-7b0fe512b8dd", "data",
		`,{"type":"script","language":"javascript","entry":"scripts/main.js","uuid":"5f0c6a8e-8f0e-4b57-9d0c-2f1f7a3f6f10","version":[1,0,0]}],"dependencies":[{"uuid":"`+resourcesID+`","version":[1,0,0]},{"module_name":"@minecraft/server","version":"2.0.0"}]`),
		"functions/qumine.mcfunction": "say QuMine pack loaded\n", "scripts/main.js": "import \"@minecraft/server\";\nconsole.warn(\"QuMine script loaded\");\n"})
	return zipOf(t, map[string]string{"rp.mcpack": string(rp), "bp.mcpack": string(bp)})
}

func restoreOffline(t *testing.T, data string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "backup-")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := archive.Create(t.Context(), data, f); err != nil {
		t.Fatal(err)
	}
	dst := mkdir(t, t.TempDir(), "restore")
	if _, err := archive.Extract(t.Context(), f, dst, archive.Options{MaxBytes: 2 << 30}); err != nil {
		t.Fatal(err)
	}
	return dst
}
