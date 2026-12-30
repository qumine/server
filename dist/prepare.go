package dist

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/qumine/server/config"
	"github.com/qumine/server/jvm"
)

var javaVersionEnv = regexp.MustCompile(`^(?:jdk-?)?(\d+)`)

// imageJavaMajor reads the Java feature version from $JAVA_VERSION, which
// the Dockerfile sets for each Java runtime stage.
func imageJavaMajor() (int, error) {
	m := javaVersionEnv.FindStringSubmatch(os.Getenv("JAVA_VERSION"))
	if m == nil {
		return 0, fmt.Errorf("cannot read the Java version from JAVA_VERSION=%q", os.Getenv("JAVA_VERSION"))
	}
	return strconv.Atoi(m[1])
}

// ArgFileName is relative to the prepared installation, independent of the world volume.
const ArgFileName = "loader/args.txt"

// Prepare unpacks the server that Download put in dir into dir/bundle,
// checks it against the image's Java, and writes runtime.json and
// version.json. Loaders use dir/loader. Launch files refer to absolute
// paths so the game can start from the data volume.
// Paperclip and the installer run with java and write to stdout and stderr.
func Prepare(ctx context.Context, dir, java string, stdout, stderr io.Writer) error {
	data, err := os.ReadFile(filepath.Join(dir, artifactFile))
	if err != nil {
		return err
	}
	var a Artifact
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	jar := filepath.Join(dir, "server.jar")
	bundle := filepath.Join(dir, "bundle")
	argFile := ""
	if a.Software.IsLoader() {
		// The argfile names paths under dir unquoted.
		if !argToken(dir) {
			return fmt.Errorf("directory %q cannot appear in a Java argfile", dir)
		}
		argFile = filepath.Join(dir, filepath.FromSlash(ArgFileName))
	}

	var mojangJar string
	switch a.Software {
	case Vanilla, Fabric, Quilt:
		if unbundled(a.Version) {
			bundle = ""
			if err := verifyFile(jar, a.Digest); err != nil {
				return err
			}
		} else {
			n, err := ExtractBundle(jar, bundle)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "unpacked %d bundled jars\n", n)
		}
		mojangJar = jar
		if a.Software == Fabric || a.Software == Quilt {
			if err := writeKnotArgs(&a, dir, jar, bundle, argFile); err != nil {
				return err
			}
		}
	case Forge, NeoForge:
		bundle = "" // The loader supplies the libraries.
		if a.classicForge() {
			mojangJar, jar, err = installClassicForge(ctx, &a, dir, java, stdout, stderr)
			if err != nil {
				return err
			}
			_, m, err := a.modernForge()
			if err != nil {
				return err
			}
			if m == nil {
				argFile = ""
			} else if err := m.prepare(filepath.Join(dir, "loader"), argFile); err != nil {
				return err
			}
			break
		}
		if mojangJar, err = installForge(ctx, &a, dir, java, argFile, stdout, stderr); err != nil {
			return err
		}
		jar = mojangJar
	default:
		// Paperclip verifies our cached Mojang jar, applies patches and exits.
		work, err := os.MkdirTemp("", "paperclip-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(work)
		if unbundled(a.Version) {
			if err := os.Rename(filepath.Join(bundle, "cache"), filepath.Join(work, "cache")); err != nil {
				return err
			}
			if err := os.Remove(bundle); err != nil {
				return err
			}
		}
		cmd := exec.CommandContext(ctx, java, "-javaagent:"+jvm.JndiGuardAgent, "-Dpaperclip.patchonly=true", "-DbundlerRepoDir="+bundle, "-jar", jar)
		cmd.Dir, cmd.Stdout, cmd.Stderr = work, stdout, stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("paperclip: %w", err)
		}
		if unbundled(a.Version) {
			// Pre-bundler Paperclip writes a self-contained patched jar
			// next to the Mojang jar in its build-time cache.
			bundle = ""
			mojangJar = filepath.Join(work, "cache", "mojang_"+a.Version+".jar")
			if err := verifyFile(mojangJar, a.GameSHA1); err != nil {
				return err
			}
			from, err := os.Open(filepath.Join(work, "cache", "patched_"+a.Version+".jar"))
			if err != nil {
				return err
			}
			defer from.Close()
			if err := copyJar(jar, from); err != nil {
				return err
			}
		} else {
			mojangJar = filepath.Join(bundle, "cache", "mojang_"+a.Version+".jar")
		}
	}
	var gv *GameVersion
	if legacy, ok := legacyVersions[a.Version]; ok {
		gv = &GameVersion{ID: a.Version, Name: a.Version, WorldVersion: legacy.data, Protocol: legacy.protocol, JavaVersion: 8, Stable: true}
	} else {
		gv, err = ReadGameVersion(mojangJar)
	}
	if err != nil {
		return err
	}
	if gv.ID != a.Version && gv.Name != a.Version {
		return fmt.Errorf("server jar is version %q, expected %q", gv.ID, a.Version)
	}
	required := max(a.JavaMajor, gv.JavaVersion)
	have, err := imageJavaMajor()
	if err != nil {
		return err
	}
	if have < required {
		return fmt.Errorf("%s %s needs Java %d, the image has Java %d", a.Software, a.Version, required, have)
	}
	ri := config.RuntimeInfo{
		Type:           a.Software.Type(),
		Version:        a.Version,
		Build:          a.Build,
		JavaMajor:      have,
		DataVersion:    gv.WorldVersion,
		ServerJar:      jar,
		BundlerRepoDir: bundle,
		LoaderVersion:  a.LoaderVersion,
		ArgFile:        argFile,
	}
	if wantsFMLLibraries(a.Software, a.Version) {
		ri.WorkingLib = filepath.Join(dir, "loader", "lib")
	}
	if _, sum := legacyLogging(a.Version); sum != "" {
		ri.Log4jConfig = filepath.Join(dir, "log4j2.xml")
		if err := verifyFile(ri.Log4jConfig, sum); err != nil {
			return err
		}
	}
	if err := writeRuntimeInfo(dir, ri); err != nil {
		return err
	}
	vj, _ := json.MarshalIndent(gv, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "version.json"), append(vj, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "prepared %s %s (build %q, loader %q, data version %d, Java %d)\n", ri.Type, ri.Version, ri.Build, ri.LoaderVersion, ri.DataVersion, ri.JavaMajor)
	return nil
}

func writeRuntimeInfo(dir string, ri config.RuntimeInfo) error {
	out, err := json.MarshalIndent(ri, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "runtime.json"), append(out, '\n'), 0644)
}

// writeKnotArgs writes the Fabric or Quilt argfile: the profile's JVM arguments,
// the vanilla bundler jar as the game jar with its unpacked bundle, the
// libraries in profile order, the main class and the profile's game
// arguments, one per line.
func writeKnotArgs(a *Artifact, dir, jar, bundle, argFile string) error {
	if !mainClassRE.MatchString(a.MainClass) || len(a.Libraries) == 0 {
		return fmt.Errorf("%s %s: incomplete artifact (main class %q, %d libraries)", a.Software, a.Version, a.MainClass, len(a.Libraries))
	}
	cp := make([]string, 0, len(a.Libraries))
	for _, l := range a.Libraries {
		if !fs.ValidPath(l.Path) {
			return fmt.Errorf("unsafe library path %q", l.Path)
		}
		p := filepath.Join(dir, filepath.FromSlash(libraryDir), filepath.FromSlash(l.Path))
		if _, err := os.Stat(p); err != nil {
			return fmt.Errorf("library %s: %w", l.Name, err)
		}
		cp = append(cp, p)
	}
	lines := slices.Clone(a.JVMArgs)
	property := "-Dfabric.gameJarPath="
	if a.Software == Quilt {
		property = "-Dloader.gameJarPath="
	}
	lines = append(lines, property+jar)
	if bundle != "" {
		lines = append(lines, "-DbundlerRepoDir="+bundle)
	}
	lines = append(lines,
		"-cp", strings.Join(cp, ":"),
		a.MainClass)
	lines = append(lines, a.GameArgs...)
	for _, l := range lines {
		if !argToken(l) {
			return fmt.Errorf("%s %s: argument %q cannot appear in a Java argfile", a.Software, a.Version, l)
		}
	}
	return os.WriteFile(argFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

// installForge runs the Forge or NeoForge installer into dir/loader, writes the argfile
// from its unix_args.txt with absolute library paths, removes the
// installer, its launch scripts and JVM arguments file, and returns the
// vanilla server jar it downloaded, checked against Mojang's SHA-1.
func installForge(ctx context.Context, a *Artifact, dir, java, argFile string, stdout, stderr io.Writer) (string, error) {
	loader := filepath.Join(dir, "loader")
	installer := filepath.Join(dir, installerJar)
	work, err := os.MkdirTemp("", "installer-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	if err := runInstaller(ctx, java, installer, work, loader, stdout, stderr); err != nil {
		return "", fmt.Errorf("%s installer: %w", a.Software, err)
	}
	for _, f := range []string{installer, installer + ".log", filepath.Join(loader, "run.sh"), filepath.Join(loader, "run.bat"), filepath.Join(loader, "user_jvm_args.txt")} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	libs := filepath.Join(dir, filepath.FromSlash(libraryDir))
	name, before := neoForgeModule(a.Version)
	module := filepath.Join("net", "neoforged", name, before+a.LoaderVersion)
	jarName := "server-" + a.Version + ".jar"
	if a.Software == Forge {
		module = filepath.Join("net", "minecraftforge", "forge", a.Version+"-"+a.LoaderVersion)
		jarName = "server-" + a.Version + "-bundled.jar"
	}
	if a.Software == Forge && a.Version == "1.17.1" {
		if err := normalizeForge1171(libs, module); err != nil {
			return "", err
		}
	}
	raw, err := os.ReadFile(filepath.Join(libs, module, "unix_args.txt"))
	if a.Software == Forge && errors.Is(err, os.ErrNotExist) {
		// Forge 1.20.3 installs the shim without a file that launches it.
		raw, err = []byte("-jar "+forgeShim(a)), nil
	}
	if err != nil {
		return "", fmt.Errorf("%s installer output: %w", a.Software, err)
	}
	args, n := rewriteArgs(string(raw), libs)
	if a.Software == Forge && n == 0 {
		args, n, err = forgeArgs(a, loader, libs, args)
		if err != nil {
			return "", err
		}
	} else if n == 0 {
		return "", fmt.Errorf("%s unix_args.txt names no libraries", a.Software)
	}
	if err := os.WriteFile(argFile, []byte(args), 0o644); err != nil {
		return "", err
	}
	fmt.Fprintf(stdout, "wrote %s (%d library paths made absolute)\n", argFile, n)
	jar := filepath.Join(libs, "net", "minecraft", "server", a.Version, jarName)
	if err := verifyFile(jar, a.GameSHA1); err != nil {
		return "", err
	}
	return jar, nil
}

// verifyFile checks an existing file against its SHA-1 or SHA-256 digest.
func verifyFile(path, digest string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha1.New()
	algo := "SHA-1"
	if len(digest) == 64 {
		h = sha256.New()
		algo = "SHA-256"
	}
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != digest {
		return fmt.Errorf("%s: %s mismatch: got %s, want %s", path, algo, got, digest)
	}
	return nil
}
