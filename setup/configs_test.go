package setup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
)

func keys(kv ...string) []runtimev1.ConfigKey {
	var out []runtimev1.ConfigKey
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, runtimev1.ConfigKey{Key: kv[i], Value: kv[i+1]})
	}
	return out
}

func applyOne(t *testing.T, dir, path string, format runtimev1.ConfigFormat, kv ...string) error {
	t.Helper()
	return ApplyConfigs(openDir(t, dir), []runtimev1.ConfigFile{{Path: path, Format: format, Set: keys(kv...)}}, nil)
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestConfigsProperties(t *testing.T) {
	dir := t.TempDir()
	const name = "plugins/voicechat/voicechat-server.properties"
	t.Run("created with its folders", func(t *testing.T) {
		if err := applyOne(t, dir, name, runtimev1.ConfigFormatProperties, "port", "30001", "voice_host", "play.example.net:30001"); err != nil {
			t.Fatal(err)
		}
		if got := read(t, filepath.Join(dir, name)); got != "port=30001\nvoice_host=play.example.net\\:30001\n" {
			t.Errorf("file = %q", got)
		}
	})
	t.Run("set in place, comments, order and other keys kept", func(t *testing.T) {
		in := "# Simple Voice Chat server config\r\n" +
			"port=24454\r\n" +
			"! another comment\r\n" +
			"bind_address=\r\n" +
			"max_voice_distance = 48.0\r\n" +
			"voice_host \\\r\n" +
			"    = old:1\r\n" +
			"\r\n" +
			"port=24455\r\n" +
			"codec=VOIP"
		write(t, filepath.Join(dir, name), in)
		if err := applyOne(t, dir, name, runtimev1.ConfigFormatProperties,
			"port", "30001", "bind_address", "*", "voice_host", "héllo world", "enable_groups", "true"); err != nil {
			t.Fatal(err)
		}
		want := "# Simple Voice Chat server config\r\n" +
			"port=30001\r\n" +
			"! another comment\r\n" +
			"bind_address=*\r\n" +
			"max_voice_distance = 48.0\r\n" +
			"voice_host=h\\u00E9llo world\r\n" +
			"\r\n" +
			"port=30001\r\n" +
			"codec=VOIP\n" +
			"enable_groups=true\n"
		if got := read(t, filepath.Join(dir, name)); got != want {
			t.Errorf("file =\n%q\nwant\n%q", got, want)
		}
	})
}

func TestConfigsUnchangedFileNotWritten(t *testing.T) {
	for _, c := range []struct {
		path   string
		format runtimev1.ConfigFormat
		body   string
	}{
		{"config/a.properties", runtimev1.ConfigFormatProperties, "# c\nport=1\n"},
		{"config/a.yml", runtimev1.ConfigFormatYAML, "port: 1\n"},
		{"config/b.yml", runtimev1.ConfigFormatYAML, "# kept as written\nport: floodgate # plain\n"},
		{"config/a.conf", runtimev1.ConfigFormatHOCON, "# c\nport: 1\n"},
	} {
		dir := t.TempDir()
		p := filepath.Join(dir, c.path)
		write(t, p, c.body)
		old := time.Now().Add(-time.Hour).Truncate(time.Second)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		value := "1"
		if strings.Contains(c.body, "floodgate") {
			value = "floodgate"
		}
		if err := applyOne(t, dir, c.path, c.format, "port", value); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(p); err != nil || !fi.ModTime().Equal(old) || read(t, p) != c.body {
			t.Errorf("%s rewritten: %v %v %q", c.path, err, fi.ModTime(), read(t, p))
		}
	}
}

func TestConfigsYAML(t *testing.T) {
	dir := t.TempDir()
	const name = "plugins/Geyser-Spigot/config.yml"
	write(t, filepath.Join(dir, name), `# Geyser config
bedrock:
  # The IP address that will listen for connections.
  address: 0.0.0.0
  port: 19132 # the port
  motd1: "Geyser"
remote:
  auth-type: online
debug-mode: false
`)
	err := applyOne(t, dir, name, runtimev1.ConfigFormatYAML,
		"bedrock.port", "30005", "remote.auth-type", "floodgate", "debug-mode", "true", "bedrock.motd1", "1.5",
		"a.yes", "yes", "a.null", "null", "a.empty", "", "a.text", "two words", "a.quoted", "007", "a.space", " 5",
		"bedrock.address", "0.0.0.0")
	if err != nil {
		t.Fatal(err)
	}
	got := read(t, filepath.Join(dir, name))
	for _, want := range []string{
		"# Geyser config",
		"  # The IP address that will listen for connections.\n  address: \"0.0.0.0\"\n",
		"  port: 30005 # the port\n",
		"  motd1: 1.5\n",
		"remote:\n  auth-type: floodgate\n",
		"debug-mode: true\n",
		"a:\n  \"yes\": \"yes\"\n  \"null\": \"null\"\n  empty: \"\"\n  text: two words\n  quoted: \"007\"\n  space: \" 5\"\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// Typed alike in YAML 1.1 and 1.2: plain numbers and booleans, every
	// other value a double-quoted string.
	for lit, want := range map[string]yamlValue{
		"30005": {Tag: "!!int"}, "-3": {Tag: "!!int"}, "1.5": {Tag: "!!float"}, "true": {Tag: "!!bool"}, "false": {Tag: "!!bool"},
		"floodgate": {Tag: "!!str"}, "two words": {Tag: "!!str"}, "yes": {Tag: "!!str", Style: yaml.DoubleQuotedStyle},
		"007": {Tag: "!!str", Style: yaml.DoubleQuotedStyle}, "1e5": {Tag: "!!str", Style: yaml.DoubleQuotedStyle},
		"0x1F": {Tag: "!!str", Style: yaml.DoubleQuotedStyle}, "True": {Tag: "!!str", Style: yaml.DoubleQuotedStyle}, "Off": {Tag: "!!str", Style: yaml.DoubleQuotedStyle},
		"": {Tag: "!!str", Style: yaml.DoubleQuotedStyle}, " 5": {Tag: "!!str", Style: yaml.DoubleQuotedStyle},
	} {
		want.Key, want.Value = "k", lit
		if got := yamlScalar("k", lit); got != want {
			t.Errorf("yamlScalar(%q) = %+v, want %+v", lit, got, want)
		}
	}
}

func TestConfigsHOCON(t *testing.T) {
	const core = `## BlueMap core config
# By changing this to true you accept Mojang's EULA.
accept-download: false

# The data folder
data: "bluemap"
render-thread-count: 1
"metrics" = true
webserver {
  port: 8100
  accept-download: false
}
scan-for-mod-resources: [
  "a",
  "b"
]
log: {
  file: "x"
}
`
	t.Run("top-level replace and append, nested keys untouched", func(t *testing.T) {
		dir := t.TempDir()
		const name = "plugins/BlueMap/core.conf"
		write(t, filepath.Join(dir, name), core)
		if err := applyOne(t, dir, name, runtimev1.ConfigFormatHOCON,
			"accept-download", "true", "metrics", "false", "port", "30002", "data", `my "maps"`,
			"scan-for-mod-resources", "false", "log", "none"); err != nil {
			t.Fatal(err)
		}
		want := `## BlueMap core config
# By changing this to true you accept Mojang's EULA.
accept-download: true

# The data folder
data: "my \"maps\""
render-thread-count: 1
metrics: false
webserver {
  port: 8100
  accept-download: false
}
scan-for-mod-resources: false
log: "none"
port: 30002
`
		if got := read(t, filepath.Join(dir, name)); got != want {
			t.Errorf("file =\n%s\nwant\n%s", got, want)
		}
	})
	t.Run("created", func(t *testing.T) {
		dir := t.TempDir()
		if err := applyOne(t, dir, "config/bluemap/webserver.conf", runtimev1.ConfigFormatHOCON, "enabled", "true", "port", "30002"); err != nil {
			t.Fatal(err)
		}
		if got := read(t, filepath.Join(dir, "config/bluemap/webserver.conf")); got != "enabled: true\nport: 30002\n" {
			t.Errorf("file = %q", got)
		}
	})
	t.Run("root braces kept", func(t *testing.T) {
		dir := t.TempDir()
		const name = "config/x.conf"
		write(t, filepath.Join(dir, name), "# c\n{\n  a: 1 // one\n  b {\n    a: 2\n  }\n}\n")
		if err := applyOne(t, dir, name, runtimev1.ConfigFormatHOCON, "a", "x", "c", "3"); err != nil {
			t.Fatal(err)
		}
		if got, want := read(t, filepath.Join(dir, name)), "# c\n{\n  a: \"x\"\n  b {\n    a: 2\n  }\nc: 3\n}\n"; got != want {
			t.Errorf("file = %q, want %q", got, want)
		}
	})
	t.Run("strings and comments do not count braces", func(t *testing.T) {
		got, err := setHOCON([]byte("a: \"{\" # {\nb: \"\"\"\n}\n\"\"\"\n// [\nc: 1\n"), keys("c", "2", "b", "3"))
		if err != nil {
			t.Fatal(err)
		}
		if want := "a: \"{\" # {\nb: 3\n// [\nc: 2\n"; string(got) != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	for _, bad := range []string{"a {\n", "a: \"\"\"x\n", "}\n", "[1]\n", "{ a: 1 }\nb: 2\n"} {
		if _, err := setHOCON([]byte(bad), keys("a", "1")); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestConfigsRefused(t *testing.T) {
	for _, c := range []struct {
		name, path string
		format     runtimev1.ConfigFormat
		setup      func(t *testing.T, dir string)
		owned      string
		want       string
	}{
		{name: "managed file", path: "config/paper-global.yml", format: runtimev1.ConfigFormatYAML, want: "may set"},
		{name: "outside plugins and config", path: "server.properties", format: runtimev1.ConfigFormatProperties, want: "may set"},
		{name: "dot segment", path: "plugins/../ops.yml", format: runtimev1.ConfigFormatYAML, want: "may set"},
		{name: "hidden file", path: "plugins/.x.yml", format: runtimev1.ConfigFormatYAML, want: "may set"},
		{name: "extension of another format", path: "plugins/a/config.yml", format: runtimev1.ConfigFormatHOCON, want: "may set"},
		{name: "addon jar", path: "plugins/a.jar", format: runtimev1.ConfigFormatProperties, want: "may set"},
		{name: "installed by the runtime", path: "config/pack.properties", format: runtimev1.ConfigFormatProperties,
			owned: "config/pack.properties", want: "installed by the runtime"},
		{name: "folder link into the state directory", path: "plugins/x/state.properties", format: runtimev1.ConfigFormatProperties,
			setup: func(t *testing.T, dir string) {
				if err := os.Mkdir(filepath.Join(dir, datadir.StateDir), 0o755); err != nil {
					t.Fatal(err)
				}
				link(t, filepath.Join("..", datadir.StateDir), filepath.Join(dir, "plugins/x"))
			}, want: "belongs to the agent"},
		{name: "file link", path: "plugins/x/a.properties", format: runtimev1.ConfigFormatProperties,
			setup: func(t *testing.T, dir string) {
				write(t, filepath.Join(dir, "world/a.properties"), "a=1\n")
				link(t, "../../world/a.properties", filepath.Join(dir, "plugins/x/a.properties"))
			}, want: "plugins/x/a.properties is a symbolic link"},
		{name: "folder link", path: "plugins/x/a.properties", format: runtimev1.ConfigFormatProperties,
			setup: func(t *testing.T, dir string) {
				write(t, filepath.Join(dir, "world/a.properties"), "a=1\n")
				link(t, "../world", filepath.Join(dir, "plugins/x"))
			}, want: "plugins/x is a symbolic link"},
		{name: "link out of the volume", path: "plugins/x/a.properties", format: runtimev1.ConfigFormatProperties,
			setup: func(t *testing.T, dir string) {
				out := t.TempDir()
				write(t, filepath.Join(out, "a.properties"), "secret=1\n")
				link(t, filepath.Join(out, "a.properties"), filepath.Join(dir, "plugins/x/a.properties"))
			}, want: "is a symbolic link"},
		{name: "a folder", path: "plugins/x/a.properties", format: runtimev1.ConfigFormatProperties,
			setup: func(t *testing.T, dir string) {
				if err := os.MkdirAll(filepath.Join(dir, "plugins/x/a.properties"), 0o755); err != nil {
					t.Fatal(err)
				}
			}, want: "not a regular file"},
		{name: "invalid YAML", path: "plugins/x/a.yml", format: runtimev1.ConfigFormatYAML,
			setup: func(t *testing.T, dir string) { write(t, filepath.Join(dir, "plugins/x/a.yml"), "a: [\n") }, want: "invalid YAML"},
		{name: "too large", path: "plugins/x/a.conf", format: runtimev1.ConfigFormatHOCON,
			setup: func(t *testing.T, dir string) {
				write(t, filepath.Join(dir, "plugins/x/a.conf"), strings.Repeat("#", maxConfigFile+1))
			}, want: "larger than"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.setup != nil {
				c.setup(t, dir)
			}
			files := []runtimev1.ConfigFile{
				{Path: "plugins/ok/ok.properties", Format: runtimev1.ConfigFormatProperties, Set: keys("a", "1")},
				{Path: c.path, Format: c.format, Set: keys("a", "2")},
				{Path: "plugins/after/after.properties", Format: runtimev1.ConfigFormatProperties, Set: keys("a", "1")},
			}
			err := ApplyConfigs(openDir(t, dir), files, func(p string) bool { return p == c.owned })
			ce, ok := errors.AsType[*ConfigError](err)
			if !ok || ce.Path != c.path || !strings.Contains(err.Error(), c.path+": ") || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want a ConfigError for %s containing %q", err, c.path, c.want)
			}
			if _, err := os.Stat(filepath.Join(dir, "plugins/after")); !errors.Is(err, os.ErrNotExist) {
				t.Error("files after the failing one were set")
			}
			for _, p := range []string{"world/a.properties", ".qumine/state.properties"} {
				if b, err := os.ReadFile(filepath.Join(dir, p)); err == nil && string(b) != "a=1\n" {
					t.Errorf("%s changed: %q", p, b)
				}
			}
		})
	}
}

func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}
