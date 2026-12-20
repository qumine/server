package setup

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/qumine/server/datadir"
)

// paperGlobalConfig is Paper's global configuration file (1.19+).
const paperGlobalConfig = "config/paper-global.yml"

// legacyPaperConfig is the pre-1.19 file Paper migrates from when
// config/paper-global.yml does not exist yet.
const legacyPaperConfig = "paper.yml"

// ConfigurePaper sets proxies.proxy-protocol and turns off Velocity and
// BungeeCord forwarding: both trust identities a proxy forwards, which
// would defeat online-mode, and the gateway is not such a proxy. With only
// a legacy paper.yml (a pre-1.19 import) the settings go there, so Paper's
// migration carries them over.
func ConfigurePaper(d *datadir.Dir, proxyProtocol bool) error {
	return d.Update(func() error { return configurePaper(d, proxyProtocol) })
}

func configurePaper(d *datadir.Dir, proxyProtocol bool) error {
	if !datadir.Exists(filepath.Join(d.Path, paperGlobalConfig)) && datadir.Exists(filepath.Join(d.Path, legacyPaperConfig)) {
		if err := mergeYAML(d, legacyPaperConfig, yamlBools(map[string]bool{
			"settings.proxy-protocol":           proxyProtocol,
			"settings.velocity-support.enabled": false,
		})); err != nil {
			return err
		}
	} else if err := mergeYAML(d, paperGlobalConfig, yamlBools(map[string]bool{
		"proxies.proxy-protocol":   proxyProtocol,
		"proxies.velocity.enabled": false,
	})); err != nil {
		return err
	}
	// spigot.yml defaults to bungeecord: false; only fix an existing file.
	if datadir.Exists(filepath.Join(d.Path, "spigot.yml")) {
		return mergeYAML(d, "spigot.yml", yamlBools(map[string]bool{"settings.bungeecord": false}))
	}
	return nil
}

// ConfigureLeaf prevents the QuantumLeaper launcher from exiting after
// creating a sample configuration on first boot. Keep runtime selection
// with the verified build and preserve any user-specified mirror settings.
func ConfigureLeaf(d *datadir.Dir) error {
	return d.Update(func() error {
		return mergeYAML(d, "config/leaf-loader.yml", yamlBools(map[string]bool{"auto-update.enabled": false}))
	})
}

// mergeYAML sets values at dotted keys in the YAML file name and writes it
// only when that changed something.
func mergeYAML(d *datadir.Dir, name string, values []yamlValue) error {
	data, err := datadir.ReadRegular(d.Root(), name, maxConfigFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading %s: %w", filepath.Base(name), err)
	}
	out, err := setYAML(data, values)
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(name), err)
	}
	if bytes.Equal(out, data) {
		return nil
	}
	return writeConfig(d, name, out)
}

// yamlValue is a scalar to set at a dotted key.
type yamlValue struct {
	Key string
	// Tag is the scalar's YAML tag ("!!bool", "!!int", "!!str", ...),
	// Value its text and Style how it is written (0: plain where possible).
	Tag, Value string
	Style      yaml.Style
}

// yamlBools are booleans at dotted keys, in key order.
func yamlBools(values map[string]bool) []yamlValue {
	var out []yamlValue
	for _, k := range slices.Sorted(maps.Keys(values)) {
		out = append(out, yamlValue{Key: k, Tag: "!!bool", Value: strconv.FormatBool(values[k])})
	}
	return out
}

// setYAML sets scalars at dotted keys in a YAML document, in order,
// creating mappings as needed and keeping the rest, comments included.
func setYAML(data []byte, values []yamlValue) ([]byte, error) {
	var doc yaml.Node
	if len(bytes.TrimSpace(data)) > 0 {
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("invalid YAML: %w", err)
		}
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, errors.New("not a YAML document")
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		*root = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	}
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("top level is not a mapping")
	}
	for _, v := range values {
		setScalar(root, strings.Split(v.Key, "."), v)
	}
	// Preserve existing indentation and avoid reflowing user text on startup.
	return yaml.Dump(&doc, yaml.WithV3Defaults(), yaml.WithIndent(2), yaml.WithLineWidth(-1))
}

// setScalar sets the scalar at keys below node, replacing whatever is in
// the way.
func setScalar(node *yaml.Node, keys []string, v yamlValue) {
	for i, k := range keys {
		var val *yaml.Node
		for j := 0; j+1 < len(node.Content); j += 2 {
			if node.Content[j].Value == k {
				val = node.Content[j+1]
				break
			}
		}
		if val == nil {
			val = &yaml.Node{}
			key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k}
			if !plainString(k) {
				key.Style = yaml.DoubleQuotedStyle
			}
			node.Content = append(node.Content, key, val)
		}
		if i == len(keys)-1 {
			if val.Kind == yaml.ScalarNode && val.Value == v.Value && val.ShortTag() == v.Tag &&
				(v.Tag != "!!str" || val.Style != 0 || plainString(val.Value)) {
				return // as it is, in its own style
			}
			comments := [3]string{val.HeadComment, val.LineComment, val.FootComment}
			*val = yaml.Node{Kind: yaml.ScalarNode, Tag: v.Tag, Value: v.Value, Style: v.Style}
			val.HeadComment, val.LineComment, val.FootComment = comments[0], comments[1], comments[2]
			return
		}
		if val.Kind != yaml.MappingNode {
			*val = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		}
		node = val
	}
}

// yaml11Words are plain scalars YAML 1.1 (SnakeYAML, which Bukkit uses)
// reads as booleans or null, in lower case.
var yaml11Words = map[string]bool{"y": true, "n": true, "yes": true, "no": true, "on": true, "off": true,
	"true": true, "false": true, "null": true}

// plainString reports whether s, written plain, is the string s in YAML
// 1.1 and 1.2 alike: it starts with a letter and is no boolean or null
// word. Others may be numbers, dates and so on in one of them.
func plainString(s string) bool {
	return s != "" && (s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z') && !yaml11Words[strings.ToLower(s)]
}
