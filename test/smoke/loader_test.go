//go:build smoke

package smoke

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
)

// The mods: code-less jars the loader loads by their metadata alone. The
// addon is served as is; the pack's mod is listed by the pack's index.
const (
	addonName = "qumine-smoke"
	addonID   = "qumine_smoke"
	packModID = "qumine_pack"
	packName  = "qumine-smoke.mrpack"
)

// The pack's overrides: server-overrides/ wins over overrides/.
const (
	overrideBoth   = "config/qumine-smoke/pack.txt"
	overrideShared = "config/qumine-smoke/shared.txt"
)

// loaderSetup is the mod and modpack a loader image is started with.
type loaderSetup struct {
	typ     string
	files   *tlsServer
	addon   []byte
	packMod []byte
	// config is the addons and modpack fields of the server config, with
	// a leading comma; runOpts are the docker run options to trust files.
	config  string
	runOpts []string
}

func setupLoader(t *testing.T, typ, version, loaderVersion string) *loaderSetup {
	t.Helper()
	t.Logf("%s %s, loader %s", typ, version, loaderVersion)
	l := &loaderSetup{typ: typ, files: newTLSServer(t), addon: modJar(t, typ, addonID), packMod: modJar(t, typ, packModID)}
	l.files.put("/mods/"+addonName+".jar", l.addon)
	l.files.put("/pack/"+packModID+".jar", l.packMod)
	pack := mrpackFile(t, typ, version, loaderVersion, l.files.url, l.packMod)
	l.files.put("/pack/"+packName, pack)

	addonSum := sha256.Sum256(l.addon)
	packSum := sha512.Sum512(pack)
	l.config = fmt.Sprintf(`,"addons":[{"name":%q,"kind":"Mod","url":%q,"checksum":"sha256:%s"}],"modpack":{"url":%q,"checksum":"sha512:%s"}`,
		addonName, l.files.url+"/mods/"+addonName+".jar", hex.EncodeToString(addonSum[:]),
		l.files.url+"/pack/"+packName, hex.EncodeToString(packSum[:]))
	l.runOpts = []string{"-v", l.files.ca + ":/etc/qumine-test/ca.pem:ro", "-e", "SSL_CERT_FILE=/etc/qumine-test/ca.pem"}
	return l
}

// modJar returns a mod without code for the loader: Fabric loads a jar
// with only fabric.mod.json. Forge and NeoForge use lowcodefml metadata.
func modJar(t *testing.T, typ, id string) []byte {
	t.Helper()
	files := map[string]string{"META-INF/MANIFEST.MF": "Manifest-Version: 1.0\r\n\r\n"}
	switch typ {
	case "Quilt":
		files["quilt.mod.json"] = fmt.Sprintf(`{"schema_version":1,"quilt_loader":{"group":"io.qumine","id":%q,"version":"1.0.0","metadata":{"name":"QuMine smoke %s"},"intermediate_mappings":"net.fabricmc:intermediary"}}`, id, id)
	case "Fabric":
		files["fabric.mod.json"] = fmt.Sprintf(`{"schemaVersion":1,"id":%q,"version":"1.0.0","name":"QuMine smoke %s","environment":"*","depends":{"fabricloader":"*"}}`, id, id)
	case "Forge", "NeoForge":
		metadata := "META-INF/mods.toml"
		if typ == "NeoForge" {
			metadata = "META-INF/neoforge.mods.toml"
		}
		files[metadata] = fmt.Sprintf(`modLoader="lowcodefml"
loaderVersion="[1,)"
license="MIT"

[[mods]]
modId=%q
version="1.0.0"
displayName="QuMine smoke %s"
`, id, id)
	default:
		t.Fatalf("no mod for %s", typ)
	}
	return zipOf(t, files)
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(content))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// mrpackFile returns a .mrpack for the game and loader: the pack's mod
// from the test's https server, a client-only file the server must not
// fetch (its URL answers 404), and two overrides.
func mrpackFile(t *testing.T, typ, game, loaderVersion, base string, packMod []byte) []byte {
	t.Helper()
	loaderKey := map[string]string{"Fabric": "fabric-loader", "Quilt": "quilt-loader", "Forge": "forge", "NeoForge": "neoforge"}[typ]
	type file struct {
		Path      string            `json:"path"`
		Hashes    map[string]string `json:"hashes"`
		Env       map[string]string `json:"env"`
		Downloads []string          `json:"downloads"`
		FileSize  int               `json:"fileSize"`
	}
	entry := func(p, url string, data []byte, server string) file {
		s1, s512 := sha1.Sum(data), sha512.Sum512(data)
		return file{Path: p, Hashes: map[string]string{"sha1": hex.EncodeToString(s1[:]), "sha512": hex.EncodeToString(s512[:])},
			Env: map[string]string{"client": "required", "server": server}, Downloads: []string{url}, FileSize: len(data)}
	}
	index, err := json.MarshalIndent(map[string]any{
		"formatVersion": 1, "game": "minecraft", "versionId": "1.0.0", "name": "QuMine smoke pack",
		"files": []file{
			entry("mods/"+packModID+".jar", base+"/pack/"+packModID+".jar", packMod, "required"),
			entry("mods/client-only.jar", base+"/pack/client-only.jar", []byte("client only"), "unsupported"),
		},
		"dependencies": map[string]string{"minecraft": game, loaderKey: loaderVersion},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return zipOf(t, map[string]string{
		"modrinth.index.json":                 string(index),
		"overrides/" + overrideBoth:           "from overrides\n",
		"overrides/" + overrideShared:         "shared\n",
		"server-overrides/" + overrideBoth:    "from server-overrides\n",
		"overrides/mods/README-not-a-mod.txt": "an override under mods/\n",
	})
}

// checkInstalled checks the addon and the pack on the volume and in the
// server's log.
func (l *loaderSetup) checkInstalled(t *testing.T, srv *server, dataDir string) {
	t.Helper()
	want := map[string]string{
		"mods/" + addonName + ".jar": string(l.addon),
		"mods/" + packModID + ".jar": string(l.packMod),
		overrideBoth:                 "from server-overrides\n",
		overrideShared:               "shared\n",
	}
	for p, content := range want {
		got, err := os.ReadFile(filepath.Join(dataDir, p))
		if err != nil || string(got) != content {
			t.Errorf("%s on the volume: %q, %v; want %d bytes", p, got, err, len(content))
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "mods/client-only.jar")); !os.IsNotExist(err) {
		t.Errorf("the client-only file of the pack is on the volume (%v)", err)
	}
	if n := l.files.requests("/pack/client-only.jar"); n != 0 {
		t.Errorf("the client-only file of the pack was asked for %d times", n)
	}
	if _, err := os.Stat(filepath.Join(dataDir, ".qumine/modpack.json")); err != nil {
		t.Errorf("no modpack state: %v", err)
	}
	if l.checkLoaded(t, srv) {
		t.Logf("addon and modpack installed, both mods loaded")
	}
}

// checkLoaded checks the server's log for both mods.
func (l *loaderSetup) checkLoaded(t *testing.T, srv *server) bool {
	t.Helper()
	logs := srv.logs(5000)
	if l.typ == "Forge" {
		logs = docker(t, "exec", srv.name, "cat", "/data/logs/debug.log")
	}
	ok := true
	for _, id := range []string{addonID, packModID} {
		if !modLoaded(l.typ, logs, id) {
			t.Errorf("the log does not show %s loaded:\n%s", id, tailLines(logs, 120))
			ok = false
		}
	}
	return ok
}

// modLoaded finds a mod in the loader's mod list: Fabric logs
// "- <id> <version>" under "Loading N mods:", NeoForge
// "<display name> <version> (<id>)" in its list of loaded mods.
func modLoaded(typ, logs, id string) bool {
	switch typ {
	case "Quilt":
		return strings.Contains(logs, id)
	case "Fabric":
		return strings.Contains(logs, "- "+id+" 1.0.0\n")
	case "Forge":
		return strings.Contains(logs, "with {"+id+"} mods - versions {1.0.0}")
	case "NeoForge":
		return strings.Contains(logs, " 1.0.0 ("+id+")")
	}
	return false
}

func tailLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// checkArchive checks that the backup holds the mods and the pack's
// files, and leaves out the loaders' caches.
func (l *loaderSetup) checkArchive(t *testing.T, archive []byte, dataDir string) {
	t.Helper()
	names := tarNames(t, archive)
	for _, p := range []string{"mods/" + addonName + ".jar", "mods/" + packModID + ".jar", overrideBoth} {
		if !strings.Contains(names, "\n"+p+"\n") {
			t.Errorf("archive lacks %s", p)
		}
	}
	for _, cache := range []string{".fabric/remappedJars", ".fabric/processedMods", ".cache/jij"} {
		if strings.Contains(names, "\n"+cache+"/") {
			t.Errorf("archive holds the loader cache %s", cache)
		} else if _, err := os.Stat(filepath.Join(dataDir, cache)); err == nil {
			t.Logf("%s is on the volume and left out of the archive", cache)
		}
	}
}

// consoleStop sends "stop" to the console and waits for the container to
// exit with 0.
func (s *server) consoleStop(timeout time.Duration) {
	s.t.Helper()
	if code, body := s.request("POST", agentv1.PathConsole, agentv1.ConsoleRequest{Command: "stop"}); code != 204 {
		s.t.Fatalf("console stop: %d %s", code, body)
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "wait", s.name).CombinedOutput()
	if err != nil {
		s.t.Fatalf("waiting for the container after a console stop: %v %s", err, out)
	}
	if code := strings.TrimSpace(string(out)); code != "0" {
		logs, _ := exec.Command("docker", "logs", "--tail", "30", s.name).CombinedOutput()
		s.t.Fatalf("exit code %s after a console stop\n%s", code, logs)
	}
	s.t.Logf("console stop: the container exited with 0 after %s", time.Since(start).Round(time.Second))
}
