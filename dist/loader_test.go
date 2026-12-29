package dist

import (
	"archive/zip"
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/qumine/server/config"
)

func hexSHA1(b []byte) string   { s := sha1.Sum(b); return hex.EncodeToString(s[:]) }
func hexSHA256(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// bundlerJar returns a minimal Mojang bundler jar for game.
func bundlerJar(game string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	lib, ver := []byte("library"), []byte("version jar")
	add := func(name string, b []byte) { w, _ := zw.Create(name); _, _ = w.Write(b) }
	v := vanillaReleases[game]
	add("version.json", fmt.Appendf(nil, `{"id":%q,"name":%q,"world_version":%d,"protocol_version":%d,"java_version":%d}`, game, game, v.world, v.protocol, v.java))
	add("META-INF/libraries.list", fmt.Appendf(nil, "%s\tcom.example:lib:1\tcom/example/lib/1/lib-1.jar\n", hexSHA256(lib)))
	add("META-INF/versions.list", fmt.Appendf(nil, "%s\t%s\t%s/server-%s.jar\n", hexSHA256(ver), game, game, game))
	add("META-INF/libraries/com/example/lib/1/lib-1.jar", lib)
	add("META-INF/versions/"+game+"/server-"+game+".jar", ver)
	zw.Close()
	return buf.Bytes()
}

// loaderFake serves Mojang, Fabric meta, Fabric's Maven and NeoForge's
// Maven over TLS. files maps paths to bodies; missing paths are 404.
type loaderFake struct {
	srv   *httptest.Server
	files map[string]string
}

func newLoaderFake(t *testing.T, gameJar []byte, games ...string) (*loaderFake, *Client) {
	f := &loaderFake{files: map[string]string{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := f.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(f.srv.Close)
	var versions []string
	for _, g := range games {
		java := 21 // legacy snapshots in the loader tests
		if v, ok := vanillaReleases[g]; ok {
			java = v.java
		}
		vj := fmt.Sprintf(`{"javaVersion":{"majorVersion":%d},"downloads":{"server":{"sha1":%q,"url":"%s/server.jar"}}}`, java, hexSHA1(gameJar), f.srv.URL)
		f.files["/v/"+g+".json"] = vj
		versions = append(versions, fmt.Sprintf(`{"id":%q,"url":"%s/v/%s.json","sha1":%q}`, g, f.srv.URL, g, hexSHA1([]byte(vj))))
	}
	f.files["/manifest"] = `{"versions":[` + strings.Join(versions, ",") + `]}`
	f.files["/server.jar"] = string(gameJar)
	return f, &Client{HTTP: f.srv.Client(), ManifestURL: f.srv.URL + "/manifest", FabricURL: f.srv.URL + "/fabric", NeoForgeURL: f.srv.URL + "/neo"}
}

var (
	asmJar          = "asm jar"
	intermediaryJar = "intermediary jar"
	fabricLoaderJar = "fabric-loader jar"
)

// fabric serves Fabric meta's server profile and its libraries. As on the
// real meta, intermediary and fabric-loader carry no checksum.
func (f *loaderFake) fabric(game, loader string, intermediary bool) {
	libs := []string{fmt.Sprintf(`{"name":"org.ow2.asm:asm:9.10.1","url":"%s/maven/","sha1":%q,"sha256":%q,"size":7}`, f.srv.URL, hexSHA1([]byte(asmJar)), hexSHA256([]byte(asmJar)))}
	if intermediary {
		libs = append(libs, fmt.Sprintf(`{"name":"net.fabricmc:intermediary:%s","url":"%s/maven/"}`, game, f.srv.URL))
		f.files["/maven/net/fabricmc/intermediary/"+game+"/intermediary-"+game+".jar"] = intermediaryJar
		f.files["/maven/net/fabricmc/intermediary/"+game+"/intermediary-"+game+".jar.sha256"] = hexSHA256([]byte(intermediaryJar))
	}
	libs = append(libs, fmt.Sprintf(`{"name":"net.fabricmc:fabric-loader:%s","url":"%s/maven"}`, loader, f.srv.URL))
	f.files["/fabric/v2/versions/loader/"+game+"/"+loader+"/server/json"] = fmt.Sprintf(`{"id":"fabric-loader-%s-%s","mainClass":"net.fabricmc.loader.impl.launch.knot.KnotServer",
		"arguments":{"game":[],"jvm":["-XX:+UnlockDiagnosticVMOptions","-XX:-UseBASE64Intrinsics"]},"libraries":[%s]}`, loader, game, strings.Join(libs, ","))
	f.files["/maven/org/ow2/asm/asm/9.10.1/asm-9.10.1.jar"] = asmJar
	f.files["/maven/net/fabricmc/fabric-loader/"+loader+"/fabric-loader-"+loader+".jar"] = fabricLoaderJar
	// Only a .sha1 beside fabric-loader: the .sha256 fallback.
	f.files["/maven/net/fabricmc/fabric-loader/"+loader+"/fabric-loader-"+loader+".jar.sha1"] = hexSHA1([]byte(fabricLoaderJar)) + "  fabric-loader.jar\n"
}

func TestResolveFabric(t *testing.T) {
	f, c := newLoaderFake(t, []byte("game"), "1.21.1", "26.4")
	// Unsorted, with a newer unstable loader: the newest stable one wins.
	f.files["/fabric/v2/versions/loader/1.21.1"] = `[{"loader":{"version":"0.20.2-beta.1","stable":false}},{"loader":{"version":"0.9.3","stable":true}},{"loader":{"version":"0.20.1","stable":true}},{"loader":{"version":"0.16.10","stable":true}}]`
	f.fabric("1.21.1", "0.20.1", true)
	f.fabric("1.21.1", "0.16.10", true)
	f.fabric("26.4", "0.20.1", false)

	a, err := c.Resolve(t.Context(), Fabric, "1.21.1", "")
	if err != nil {
		t.Fatal(err)
	}
	if a.LoaderVersion != "0.20.1" || a.Build != "" || a.Algorithm != "sha1" || a.Digest != hexSHA1([]byte("game")) || a.JavaMajor != 21 {
		t.Errorf("artifact %+v", a)
	}
	if a.MainClass != "net.fabricmc.loader.impl.launch.knot.KnotServer" || !slices.Equal(a.JVMArgs, []string{"-XX:+UnlockDiagnosticVMOptions", "-XX:-UseBASE64Intrinsics"}) {
		t.Errorf("launch %q %q", a.MainClass, a.JVMArgs)
	}
	want := []Library{
		{Name: "org.ow2.asm:asm:9.10.1", Path: "org/ow2/asm/asm/9.10.1/asm-9.10.1.jar", URL: f.srv.URL + "/maven/org/ow2/asm/asm/9.10.1/asm-9.10.1.jar", Algorithm: "sha256", Digest: hexSHA256([]byte(asmJar))},
		{Name: "net.fabricmc:intermediary:1.21.1", Path: "net/fabricmc/intermediary/1.21.1/intermediary-1.21.1.jar", URL: f.srv.URL + "/maven/net/fabricmc/intermediary/1.21.1/intermediary-1.21.1.jar", Algorithm: "sha256", Digest: hexSHA256([]byte(intermediaryJar))},
		{Name: "net.fabricmc:fabric-loader:0.20.1", Path: "net/fabricmc/fabric-loader/0.20.1/fabric-loader-0.20.1.jar", URL: f.srv.URL + "/maven/net/fabricmc/fabric-loader/0.20.1/fabric-loader-0.20.1.jar", Algorithm: "sha1", Digest: hexSHA1([]byte(fabricLoaderJar))},
	}
	if !slices.Equal(a.Libraries, want) {
		t.Errorf("libraries\n%+v\nwant\n%+v", a.Libraries, want)
	}

	if a, err := c.Resolve(t.Context(), Fabric, "1.21.1", "0.16.10"); err != nil || a.LoaderVersion != "0.16.10" {
		t.Errorf("pinned: %+v %v", a, err)
	}
	// 26.x has no intermediary; the class path is the profile's.
	a, err = c.Resolve(t.Context(), Fabric, "26.4", "0.20.1")
	if err != nil || a.JavaMajor != 25 || len(a.Libraries) != 2 || strings.Contains(a.Libraries[1].Name, "intermediary") {
		t.Errorf("26.4: %+v %v", a, err)
	}
	if _, err := c.Resolve(t.Context(), Fabric, "1.21.1", "0.99.0"); err == nil {
		t.Error("an unknown pin was accepted")
	}
	if _, err := c.Resolve(t.Context(), Fabric, "1.21.1", "../../x"); err == nil || !strings.Contains(err.Error(), "invalid game version") {
		t.Errorf("unsafe pin: %v", err)
	}

	t.Run("no stable loader", func(t *testing.T) {
		f.files["/fabric/v2/versions/loader/26.4"] = `[{"loader":{"version":"0.21.0-beta.1","stable":false}}]`
		if _, err := c.Resolve(t.Context(), Fabric, "26.4", ""); err == nil || !strings.Contains(err.Error(), "pin one") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("no checksum anywhere", func(t *testing.T) {
		delete(f.files, "/maven/net/fabricmc/fabric-loader/0.16.10/fabric-loader-0.16.10.jar.sha1")
		if _, err := c.Resolve(t.Context(), Fabric, "1.21.1", "0.16.10"); err == nil || !strings.Contains(err.Error(), "no checksum") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a non-https library", func(t *testing.T) {
		p := "/fabric/v2/versions/loader/1.21.1/0.20.1/server/json"
		f.files[p] = strings.Replace(f.files[p], `"url":"https://`, `"url":"http://`, 1)
		if _, err := c.Resolve(t.Context(), Fabric, "1.21.1", "0.20.1"); err == nil || !strings.Contains(err.Error(), "non-https") {
			t.Errorf("err = %v", err)
		}
	})
}

func TestFabricDownloadFailures(t *testing.T) {
	f, c := newLoaderFake(t, []byte("game"), "1.21.1")
	f.fabric("1.21.1", "0.20.1", true)
	a, err := c.Resolve(t.Context(), Fabric, "1.21.1", "0.20.1")
	if err != nil {
		t.Fatal(err)
	}
	// A library whose bytes changed after resolving is refused.
	f.files["/maven/net/fabricmc/fabric-loader/0.20.1/fabric-loader-0.20.1.jar"] = "tampered"
	if err := c.Download(t.Context(), a, t.TempDir(), io.Discard); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Errorf("tampered library: %v", err)
	}
	// A library path out of the directory is refused before downloading.
	bad := *a
	bad.Libraries = []Library{{Name: "x:y:1", Path: "../escape.jar", URL: a.Libraries[0].URL, Algorithm: "sha256", Digest: a.Libraries[0].Digest}}
	if err := c.Download(t.Context(), &bad, t.TempDir(), io.Discard); err == nil || !strings.Contains(err.Error(), "unsafe library path") {
		t.Errorf("unsafe path: %v", err)
	}
	// Exercise the real size limit without sending 64 MiB through a TLS server.
	c.HTTP = &http.Client{Transport: http.NewFileTransportFS(fstest.MapFS{
		"server.jar":  {Data: []byte("game")},
		"library.jar": {Data: make([]byte, maxLibrarySize+1)},
	})}
	a.Libraries = a.Libraries[:1]
	a.Libraries[0].URL = f.srv.URL + "/library.jar"
	if err := c.Download(t.Context(), a, t.TempDir(), io.Discard); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("oversized library: %v", err)
	}
}

func TestNeoForgePrefix(t *testing.T) {
	for game, want := range map[string]string{
		"1.21": "21.0.", "1.20.4": "20.4.", "1.20.1": "47.1.",
		"26.1.2": "26.1.2.",
		"1":      "", "1.21.1.1": "", "26.1.x": "", "0.1": "",
	} {
		got, err := neoForgePrefix(game)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("neoForgePrefix(%q) = %q, %v; want %q", game, got, err, want)
		}
	}
}

func TestResolveNeoForge(t *testing.T) {
	f, c := newLoaderFake(t, []byte("game"), "1.20.1", "1.21.1", "26.1", "26.4", "25w14a")
	f.files["/neo/api/maven/versions/releases/net/neoforged/neoforge"] = `{"isSnapshot":false,"versions":[
		"0.25w14craftmine.3-beta","20.2.3-beta","21.1.9","21.1.268","21.1.100","21.10.64",
		"26.1.0.0-alpha.1+snapshot-1","26.1.0.19-beta","26.1.1.15-beta","26.1.2.130",
		"26.3.0.119","26.4.0.31-beta","26.4.0.32-beta"]}`
	installer := func(v string) string {
		return "/neo/releases/net/neoforged/neoforge/" + v + "/neoforge-" + v + "-installer.jar"
	}
	for _, v := range []string{"21.1.268", "26.4.0.32-beta"} {
		f.files[installer(v)] = "installer " + v
		f.files[installer(v)+".sha256"] = hexSHA256([]byte("installer " + v))
	}

	a, err := c.Resolve(t.Context(), NeoForge, "1.21.1", "")
	if err != nil {
		t.Fatal(err)
	}
	if a.LoaderVersion != "21.1.268" || a.URL != f.srv.URL+installer("21.1.268") || a.Algorithm != "sha256" ||
		a.Digest != hexSHA256([]byte("installer 21.1.268")) || a.GameSHA1 != hexSHA1([]byte("game")) || a.Build != "" {
		t.Errorf("1.21.1: %+v", a)
	}
	// 1.20.1 is published as Forge. Packs name the loader's part alone.
	f.files["/neo/api/maven/versions/releases/net/neoforged/forge"] = `{"versions":["1.20.1-47.1.99","1.20.1-47.1.106","47.1.82"]}`
	early := "/neo/releases/net/neoforged/forge/1.20.1-47.1.106/forge-1.20.1-47.1.106-installer.jar"
	f.files[early+".sha256"] = hexSHA256([]byte("early"))
	for _, pin := range []string{"", "47.1.106"} {
		if a, err := c.Resolve(t.Context(), NeoForge, "1.20.1", pin); err != nil || a.LoaderVersion != "47.1.106" || a.URL != f.srv.URL+early {
			t.Errorf("1.20.1@%s: %+v %v", pin, a, err)
		}
	}
	// 26.1's prefix is 26.1.0., so 26.1.2.130 does not count: only
	// pre-releases are left.
	if _, err := c.Resolve(t.Context(), NeoForge, "26.1", ""); err == nil || !strings.Contains(err.Error(), "only pre-releases (newest 26.1.0.19-beta)") {
		t.Errorf("26.1: %v", err)
	}
	if _, err := c.Resolve(t.Context(), NeoForge, "26.4", ""); err == nil || !strings.Contains(err.Error(), "pin one explicitly") {
		t.Errorf("26.4 unpinned: %v", err)
	}
	if a, err := c.Resolve(t.Context(), NeoForge, "26.4", "26.4.0.32-beta"); err != nil || a.LoaderVersion != "26.4.0.32-beta" {
		t.Errorf("26.4 pinned: %+v %v", a, err)
	}
	if _, err := c.Resolve(t.Context(), NeoForge, "26.4", "26.3.0.119"); err == nil || !strings.Contains(err.Error(), "not for Minecraft 26.4") {
		t.Errorf("another game's pin: %v", err)
	}
	if _, err := c.Resolve(t.Context(), NeoForge, "26.4", "26.4.0.99"); err == nil {
		t.Error("a pin without an installer was accepted")
	}
	if _, err := c.Resolve(t.Context(), NeoForge, "25w14a", ""); err == nil {
		t.Error("a snapshot was accepted")
	}
}

// Forge repeats the game in some Maven versions, and only a definite "not
// found" may lead to the next name.
func TestResolveForge(t *testing.T) {
	f, c := newLoaderFake(t, bundlerJar("1.12.2"), "1.8.9", "1.9.4", "1.10", "1.10.2", "1.12.2")
	c.ForgeURL, c.ForgePromotionsURL = f.srv.URL+"/forge", f.srv.URL+"/promotions"
	f.files["/promotions"] = `{"promos":{"1.8.9-recommended":"11.15.1.2318","1.9.4-recommended":"12.17.0.2317","1.10-latest":"12.18.0.2000","1.12.2-recommended":"14.23.5.2859"}}`
	installer := func(v string) string { return "/forge/" + v + "/forge-" + v + "-installer.jar" }
	for _, v := range []string{"1.8.9-11.15.1.2318-1.8.9", "1.8.9-11.15.0.1656", "1.9.4-12.17.0.2317-1.9.4", "1.10-12.18.0.2000-1.10.0", "1.10.2-12.18.0.2007-1.10.0", "1.12.2-14.23.5.2859"} {
		f.files[installer(v)+".sha1"] = strings.Repeat("a", 40)
	}
	for _, tc := range []struct{ game, pin, want string }{
		{"1.8.9", "", "1.8.9-11.15.1.2318-1.8.9"}, {"1.8.9", "11.15.0.1656", "1.8.9-11.15.0.1656"},
		{"1.9.4", "", "1.9.4-12.17.0.2317-1.9.4"}, {"1.10", "", "1.10-12.18.0.2000-1.10.0"},
		{"1.10.2", "12.18.0.2007", "1.10.2-12.18.0.2007-1.10.0"}, {"1.12.2", "", "1.12.2-14.23.5.2859"},
	} {
		a, err := c.Resolve(t.Context(), Forge, tc.game, tc.pin)
		if err != nil || a.URL != f.srv.URL+installer(tc.want) || !strings.HasPrefix(tc.want, tc.game+"-"+a.LoaderVersion) {
			t.Errorf("%s %s: %+v, %v", tc.game, tc.pin, a, err)
		}
	}
	if _, err := c.Resolve(t.Context(), Forge, "1.12.2", "14.23.5.1"); err == nil || Unverified(err) {
		t.Errorf("a loader that doesn't exist: %v", err)
	}
	// 1.8.9 tries the name with the game first. While its checksum can't be
	// read, the other name proves nothing.
	f.files[installer("1.8.9-11.15.0.1656-1.8.9")+".sha256"] = "<html>try again later</html>"
	if a, err := c.Resolve(t.Context(), Forge, "1.8.9", "11.15.0.1656"); err == nil {
		t.Errorf("took %s although the first name gave no definite answer", a.URL)
	}
}

// The two formats of unix_args.txt, shortened from NeoForge 21.1.268 and 26.3.0.119.
const (
	unixArgs1211 = `-p libraries/cpw/mods/bootstraplauncher/2.0.2/bootstraplauncher-2.0.2.jar:libraries/cpw/mods/securejarhandler/3.0.8/securejarhandler-3.0.8.jar
--add-modules ALL-MODULE-PATH
--add-opens java.base/java.util.jar=cpw.mods.securejarhandler
-DignoreList=bootstraplauncher-2.0.2.jar,securejarhandler-3.0.8.jar
-Dfml.pluginLayerLibraries=
-Dfml.gameLayerLibraries=
-DlibraryDirectory=libraries
-DlegacyClassPath=libraries/a/a.jar:libraries/b/b.jar
cpw.mods.bootstraplauncher.BootstrapLauncher
--launchTarget forgeserver
--fml.neoForgeVersion 21.1.268
`
	unixArgs263 = `--add-opens java.base/java.lang.invoke=ALL-UNNAMED
-DlibraryDirectory=libraries
-classpath
libraries/net/neoforged/fancymodloader/earlydisplay/12.0.17/earlydisplay-12.0.17.jar:libraries/x/y.jar
net.neoforged.fml.startup.Server
--fml.neoForgeVersion 26.3.0.119
--fml.mcVersion 26.3`
)

func TestRewriteArgs(t *testing.T) {
	const lib = "/opt/qumine/loader/libraries"
	got, n := rewriteArgs(unixArgs1211, lib)
	want := strings.NewReplacer(
		"-p libraries/", "-p "+lib+"/",
		":libraries/", ":"+lib+"/",
		"=libraries\n", "="+lib+"\n",
		"=libraries/", "="+lib+"/",
	).Replace(unixArgs1211)
	if got != want || n != 5 {
		t.Errorf("1.21.1 (%d):\n%s\nwant\n%s", n, got, want)
	}
	got, n = rewriteArgs(unixArgs263, lib)
	if n != 3 || strings.Contains(strings.ReplaceAll(got, lib, ""), "libraries") ||
		!strings.Contains(got, "\n"+lib+"/net/neoforged/fancymodloader/") || !strings.Contains(got, "-DlibraryDirectory="+lib+"\n") {
		t.Errorf("26.3 (%d):\n%s", n, got)
	}
	// Adjacent paths, a path at the end, and look-alikes left alone.
	got, n = rewriteArgs("libraries libraries\n-Dx=librariesX -Dlibraries.y=1 /a/libraries/b\nlibraries", lib) //nolint:dupword // Both consecutive paths must be rewritten.
	if want := lib + " " + lib + "\n-Dx=librariesX -Dlibraries.y=1 /a/libraries/b\n" + lib; got != want || n != 3 {
		t.Errorf("edge cases (%d): %q", n, got)
	}
}

func writeArtifact(t *testing.T, dir string, a *Artifact) {
	t.Helper()
	data, _ := json.Marshal(a)
	if err := os.WriteFile(filepath.Join(dir, artifactFile), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readRuntime(t *testing.T, dir string) config.RuntimeInfo {
	t.Helper()
	ri, err := config.LoadRuntimeInfo(filepath.Join(dir, "runtime.json"))
	if err != nil {
		t.Fatal(err)
	}
	return *ri
}

func TestPrepareFabric(t *testing.T) {
	t.Setenv("JAVA_VERSION", "jdk-25.0.1+8")
	dir := t.TempDir()
	game := bundlerJar("1.21.1")
	f, c := newLoaderFake(t, game, "1.21.1")
	f.fabric("1.21.1", "0.20.1", true)
	a, err := c.Resolve(t.Context(), Fabric, "1.21.1", "0.20.1")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Download(t.Context(), a, dir, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := Prepare(t.Context(), dir, "java-is-not-run", io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	l := filepath.Join(dir, "loader/libraries")
	want := strings.Join([]string{
		"-XX:+UnlockDiagnosticVMOptions",
		"-XX:-UseBASE64Intrinsics",
		"-Dfabric.gameJarPath=" + filepath.Join(dir, "server.jar"),
		"-DbundlerRepoDir=" + filepath.Join(dir, "bundle"),
		"-cp",
		l + "/org/ow2/asm/asm/9.10.1/asm-9.10.1.jar:" + l + "/net/fabricmc/intermediary/1.21.1/intermediary-1.21.1.jar:" + l + "/net/fabricmc/fabric-loader/0.20.1/fabric-loader-0.20.1.jar",
		"net.fabricmc.loader.impl.launch.knot.KnotServer",
	}, "\n") + "\n"
	if b, _ := os.ReadFile(filepath.Join(dir, "loader/args.txt")); string(b) != want {
		t.Errorf("args.txt:\n%s\nwant\n%s", b, want)
	}
	ri := readRuntime(t, dir)
	if ri.Type != "Fabric" || ri.Version != "1.21.1" || ri.LoaderVersion != "0.20.1" || ri.ArgFile != filepath.Join(dir, "loader/args.txt") ||
		ri.ServerJar != filepath.Join(dir, "server.jar") || ri.BundlerRepoDir != filepath.Join(dir, "bundle") || ri.DataVersion != 3955 || ri.Build != "" {
		t.Errorf("runtime.json %+v", ri)
	}
	for path, want := range map[string]string{
		"bundle/versions/1.21.1/server-1.21.1.jar":                                    "version jar",
		"bundle/libraries/com/example/lib/1/lib-1.jar":                                "library",
		"loader/libraries/org/ow2/asm/asm/9.10.1/asm-9.10.1.jar":                      asmJar,
		"loader/libraries/net/fabricmc/intermediary/1.21.1/intermediary-1.21.1.jar":   intermediaryJar,
		"loader/libraries/net/fabricmc/fabric-loader/0.20.1/fabric-loader-0.20.1.jar": fabricLoaderJar,
	} {
		if got, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v, want %q", path, got, err, want)
		}
	}

	t.Run("a missing library", func(t *testing.T) {
		if err := os.Remove(filepath.Join(dir, "loader/libraries", a.Libraries[2].Path)); err != nil {
			t.Fatal(err)
		}
		if err := Prepare(t.Context(), dir, "java", io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "fabric-loader") {
			t.Errorf("err = %v", err)
		}
	})
}

// fakeInstaller is a "java" that does what NeoForge's installer does to
// its target directory: libraries with unix_args.txt and the vanilla jar,
// plus the launch scripts Prepare removes.
const fakeInstaller = `#!/bin/sh
set -e
[ "$1" = -javaagent:/opt/qumine/jndiguard/agent.jar ] || exit 7
shift
[ "$1" = "-Dhttps.proxyHost=forward.example" ] && [ "$2" = "-Dhttps.proxyPort=3128" ] || exit 8
while [ "${1#-D}" != "$1" ];do shift;done
[ "$1" = -jar ] && [ "$3" = --installServer ] || exit 9
d="$4/libraries/net/neoforged/neoforge/$NEO_VERSION"
mkdir -p "$d" "$4/libraries/net/minecraft/server/$GAME"
cp "$NEO_ARGS" "$d/unix_args.txt"
cp "$GAME_JAR" "$4/libraries/net/minecraft/server/$GAME/server-$GAME.jar"
touch "$4/run.sh" "$4/run.bat" "$4/user_jvm_args.txt" "$2.log"
`

func TestPrepareNeoForge(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://forward.example:3128")
	t.Setenv("JAVA_VERSION", "jdk-25.0.1+8")
	tools := t.TempDir()
	java := filepath.Join(tools, "java")
	if err := os.WriteFile(java, []byte(fakeInstaller), 0o755); err != nil {
		t.Fatal(err)
	}
	gameJar := bundlerJar("26.3")
	if err := os.WriteFile(filepath.Join(tools, "game.jar"), gameJar, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "args"), []byte(unixArgs263), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NEO_VERSION", "26.3.0.119")
	t.Setenv("GAME", "26.3")
	t.Setenv("GAME_JAR", filepath.Join(tools, "game.jar"))
	t.Setenv("NEO_ARGS", filepath.Join(tools, "args"))

	prepare := func(sha string) (string, error) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, installerJar), []byte("installer"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeArtifact(t, dir, &Artifact{Software: NeoForge, Version: "26.3", LoaderVersion: "26.3.0.119", JavaMajor: 21, GameSHA1: sha})
		return dir, Prepare(t.Context(), dir, java, io.Discard, io.Discard)
	}
	dir, err := prepare(hexSHA1(gameJar))
	if err != nil {
		t.Fatal(err)
	}
	libs := filepath.Join(dir, "loader/libraries")
	args, _ := os.ReadFile(filepath.Join(dir, "loader/args.txt"))
	if want, _ := rewriteArgs(unixArgs263, libs); string(args) != want {
		t.Errorf("args.txt:\n%s", args)
	}
	ri := readRuntime(t, dir)
	if ri.Type != "NeoForge" || ri.LoaderVersion != "26.3.0.119" || ri.ArgFile != filepath.Join(dir, "loader/args.txt") ||
		ri.ServerJar != filepath.Join(libs, "net/minecraft/server/26.3/server-26.3.jar") || ri.BundlerRepoDir != "" || ri.DataVersion != 5023 || ri.JavaMajor != 25 {
		t.Errorf("runtime.json %+v", ri)
	}
	for _, gone := range []string{installerJar, installerJar + ".log", "loader/run.sh", "loader/run.bat", "loader/user_jvm_args.txt", "bundle"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s left behind", gone)
		}
	}

	// The jar the installer downloaded must be Mojang's.
	if _, err := prepare(strings.Repeat("0", 40)); err == nil || !strings.Contains(err.Error(), "SHA-1") {
		t.Errorf("wrong game jar: %v", err)
	}
	// The image must satisfy the jar's Java requirement, not only the artifact's.
	t.Setenv("JAVA_VERSION", "21")
	if _, err := prepare(hexSHA1(gameJar)); err == nil || !strings.Contains(err.Error(), "needs Java 25") {
		t.Errorf("old Java: %v", err)
	}
	// A failing installer fails the build.
	t.Setenv("NEO_ARGS", filepath.Join(tools, "missing"))
	if _, err := prepare(hexSHA1(gameJar)); err == nil || !strings.Contains(err.Error(), "exit status") {
		t.Errorf("failing installer: %v", err)
	}
}

// The installer of Forge 1.17.1 writes the entries of two jars in another
// order each time. The installation has to be the same anyway, as its
// checksum is pinned before a server installs it.
func TestForge1171IsReproducible(t *testing.T) {
	t.Setenv("JAVA_VERSION", "17")
	tools := t.TempDir()
	const java = `#!/bin/sh
set -e
while [ "$1" != -jar ];do shift;done
g="$4/libraries/net/minecraft/server"
f="$4/libraries/net/minecraftforge/forge/1.17.1-37.1.1"
mkdir -p "$g/1.17.1" "$g/1.17.1-20210706.113038" "$f"
cp "$TOOLS/args" "$f/unix_args.txt"
cp "$TOOLS/game.jar" "$g/1.17.1/server-1.17.1-bundled.jar"
cp "$TOOLS/$RUN.jar" "$g/1.17.1-20210706.113038/server-1.17.1-20210706.113038-srg.jar"
cp "$TOOLS/$RUN.jar" "$f/forge-1.17.1-37.1.1-server.jar"
cp "$TOOLS/$RUN.jar" "$f/forge-1.17.1-37.1.1-universal.jar"
`
	entries := func(names ...string) []byte {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		for _, name := range names {
			w, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(w, "the class %s", name)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	game := bundlerJar("1.17.1")
	for name, content := range map[string][]byte{
		"java": []byte(java), "args": []byte(unixArgs263), "game.jar": game,
		"first.jar":  entries("META-INF/MANIFEST.MF", "a/B.class", "a/A.class", "META-INF/X.SF"),
		"second.jar": entries("a/A.class", "META-INF/X.SF", "META-INF/MANIFEST.MF", "a/B.class"),
	} {
		if err := os.WriteFile(filepath.Join(tools, name), content, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TOOLS", tools)
	const forge = "loader/libraries/net/minecraftforge/forge/1.17.1-37.1.1/forge-1.17.1-37.1.1-"
	jars := []string{"loader/libraries/net/minecraft/server/1.17.1-20210706.113038/server-1.17.1-20210706.113038-srg.jar", forge + "server.jar"}
	var got [2][][]byte
	for i, run := range []string{"first", "second"} {
		t.Setenv("RUN", run)
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, installerJar), []byte("installer"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeArtifact(t, dir, &Artifact{Software: Forge, Version: "1.17.1", LoaderVersion: "37.1.1", JavaMajor: 17, GameSHA1: hexSHA1(game)})
		if err := Prepare(t.Context(), dir, filepath.Join(tools, "java"), io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
		for _, jar := range jars {
			b, err := os.ReadFile(filepath.Join(dir, jar))
			if err != nil {
				t.Fatal(err)
			}
			got[i] = append(got[i], b)
		}
		// Published jars stay as they are.
		if b, _ := os.ReadFile(filepath.Join(dir, forge+"universal.jar")); hexSHA256(b) != hexSHA256(entriesOf(t, tools, run)) {
			t.Error("a published jar was rewritten")
		}
	}
	for i, jar := range jars {
		if !bytes.Equal(got[0][i], got[1][i]) {
			t.Errorf("%s differs between two installations", filepath.Base(jar))
		}
		z, err := zip.NewReader(bytes.NewReader(got[1][i]), int64(len(got[1][i])))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, f := range z.File {
			names = append(names, f.Name)
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			if b, err := io.ReadAll(r); err != nil || string(b) != "the class "+f.Name {
				t.Errorf("%s: %q, %v", f.Name, b, err)
			}
		}
		// Java's stream reader finds a manifest only at the front.
		if want := []string{"META-INF/MANIFEST.MF", "META-INF/X.SF", "a/A.class", "a/B.class"}; !slices.Equal(names, want) {
			t.Errorf("entries %q", names)
		}
	}
}

func entriesOf(t *testing.T, dir, run string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, run+".jar"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}
