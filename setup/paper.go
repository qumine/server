package setup

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/qumine/server/datadir"
)

// paperGlobalConfig is Paper's global configuration file since 1.19.
const paperGlobalConfig = "config/paper-global.yml"

// legacyPaperConfig is the file Paper reads before 1.19. Later versions move
// one they find into paperGlobalConfig.
const legacyPaperConfig = "paper.yml"

// ConfigurePaper sets proxy-protocol in the file that version reads, and
// turns off Velocity and BungeeCord forwarding: both trust identities a proxy
// forwards, which would defeat online-mode, and the gateway is not such a
// proxy. Since 1.19 an older paper.yml, from an import or an upgrade, gets the
// settings too, so Paper's migration carries them over.
func ConfigurePaper(d *datadir.Dir, version string, proxyProtocol bool) error {
	return d.Update(func() error { return configurePaper(d, version, proxyProtocol) })
}

func configurePaper(d *datadir.Dir, version string, proxyProtocol bool) error {
	current := atLeast(version, 19, 0)
	legacy := datadir.Exists(filepath.Join(d.Path, legacyPaperConfig))
	// Paper creates a missing file with everything off.
	if legacy || !current && proxyProtocol {
		if err := mergeYAML(d, legacyPaperConfig, []yamlValue{
			yamlScalar("settings.proxy-protocol", strconv.FormatBool(proxyProtocol)),
			yamlScalar("settings.velocity-support.enabled", "false"),
		}); err != nil {
			return err
		}
	}
	// Beside a paper.yml still to migrate, Paper creates the new file itself.
	if current && (!legacy || datadir.Exists(filepath.Join(d.Path, paperGlobalConfig))) {
		if err := mergeYAML(d, paperGlobalConfig, []yamlValue{
			yamlScalar("proxies.proxy-protocol", strconv.FormatBool(proxyProtocol)),
			yamlScalar("proxies.velocity.enabled", "false"),
		}); err != nil {
			return err
		}
	}
	// spigot.yml defaults to bungeecord: false; only fix an existing file.
	if datadir.Exists(filepath.Join(d.Path, "spigot.yml")) {
		return mergeYAML(d, "spigot.yml", []yamlValue{yamlScalar("settings.bungeecord", "false")})
	}
	return nil
}

// ConfigureLeaf prevents the QuantumLeaper launcher from exiting after
// creating a sample configuration on first boot. Keep runtime selection
// with the verified build and preserve any user-specified mirror settings.
func ConfigureLeaf(d *datadir.Dir) error {
	return d.Update(func() error {
		return mergeYAML(d, "config/leaf-loader.yml", []yamlValue{yamlScalar("auto-update.enabled", "false")})
	})
}

// mergeYAML sets values at dotted keys in the YAML file name and writes it
// only when that changed something.
func mergeYAML(d *datadir.Dir, name string, values []yamlValue) error {
	data, err := datadir.ReadRegular(d.Root(), name, maxConfigFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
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

// setYAML sets scalars at dotted keys in a YAML document, in order,
// creating mappings as needed and keeping the rest, comments included. It
// returns data itself when every key has its value already, and fails when
// the edit would lose a later document or change what an alias stands for.
func setYAML(data []byte, values []yamlValue) ([]byte, error) {
	var doc yaml.Node
	if len(bytes.TrimSpace(data)) > 0 {
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("invalid YAML: %w", err)
		}
	}
	var comments string
	if doc.Kind == 0 || len(doc.Content) == 1 && doc.Content[0].ShortTag() == "!!null" {
		// The parser drops comments that belong to no value.
		comments = yamlComments(string(data))
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, errors.New("not a YAML document")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("top level is not a mapping")
	}
	before, aliases := readYAML(root), hasAlias(root)
	changed := false
	for _, v := range values {
		keys := strings.Split(v.Key, ".")
		if !v.setIn(readYAML(root), keys) {
			setScalar(root, keys, v)
			changed = true
		}
	}
	if !changed {
		return data, nil
	}
	if err := checkLaterDocuments(data); err != nil {
		return nil, err
	}
	// Two-space indentation, and no reflowing of long user text.
	out, err := yaml.Dump(&doc, yaml.WithV3Defaults(), yaml.WithIndent(2), yaml.WithLineWidth(-1))
	if err != nil {
		return nil, err
	}
	if aliases {
		// Compare what a reader gets: the edit may have removed an anchor
		// or changed a value that other keys share.
		var edited yaml.Node
		err := yaml.Unmarshal(out, &edited)
		if err == nil {
			after := readYAML(edited.Content[0])
			for _, v := range values {
				keys := strings.Split(v.Key, ".")
				before, after = withoutKey(before, keys), withoutKey(after, keys)
			}
			if !reflect.DeepEqual(before, after) {
				err = errors.New("other keys would change")
			}
		}
		if err != nil {
			return nil, fmt.Errorf("cannot set a value that an anchor or alias shares with other keys, write it out in the file first: %w", err)
		}
	}
	return append([]byte(comments), out...), nil
}

// yamlBreaks turns every YAML line break into the one Dump writes.
var yamlBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")

// yamlComments returns the comments and blank lines of a file without any
// other content than null.
func yamlComments(text string) string {
	var b strings.Builder
	for line := range strings.Lines(yamlBreaks.Replace(text)) {
		before, _, comment := strings.Cut(line, "#")
		switch {
		case strings.Trim(before, " \t\n") == "":
			b.WriteString(line)
		case comment:
			b.WriteString(line[len(before):])
		}
	}
	if s := b.String(); s != "" && !strings.HasSuffix(s, "\n") {
		b.WriteByte('\n')
	}
	return b.String()
}

// checkLaterDocuments fails when data has content or comments in a document
// after the first, which an edit would drop.
func checkLaterDocuments(data []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for i := 0; ; i++ {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("invalid YAML: %w", err)
		}
		if i == 0 {
			continue
		}
		root := doc.Content[0]
		if root.ShortTag() != "!!null" || doc.HeadComment+doc.FootComment+root.HeadComment+root.LineComment+root.FootComment != "" {
			return errors.New("has more than one YAML document, only a file with one can be changed")
		}
	}
}

func hasAlias(n *yaml.Node) bool {
	return n.Kind == yaml.AliasNode || slices.ContainsFunc(n.Content, hasAlias)
}

// yamlRead is a scalar as a reader gets it. ambiguous marks a plain string
// that YAML 1.1 may read as another type.
type yamlRead struct {
	tag, value string
	ambiguous  bool
}

// setIn reports whether v is set at keys in tree, from readYAML.
func (v yamlValue) setIn(tree any, keys []string) bool {
	for _, k := range keys {
		m, _ := tree.(map[string]any)
		tree = m[k]
	}
	return tree == any(yamlRead{tag: v.Tag, value: v.Value})
}

// readYAML returns n with its aliases and merges (<<) resolved: a
// map[string]any, []any or yamlRead. As in SnakeYAML, the last of duplicate
// keys counts. An alias inside its own anchor reads as nil.
func readYAML(n *yaml.Node) any {
	seen := map[*yaml.Node]any{}
	var read func(n *yaml.Node) any
	read = func(n *yaml.Node) any {
		if v, ok := seen[n]; ok {
			return v
		}
		seen[n] = nil
		var out any
		switch n.Kind {
		case yaml.AliasNode:
			out = read(n.Alias)
		case yaml.SequenceNode:
			list := make([]any, len(n.Content))
			for i, c := range n.Content {
				list[i] = read(c)
			}
			out = list
		case yaml.MappingNode:
			m, merged := map[string]any{}, map[string]any{}
			for i := 0; i+1 < len(n.Content); i += 2 {
				key, val := n.Content[i], read(n.Content[i+1])
				switch {
				case key.ShortTag() == "!!merge":
					sources, ok := val.([]any)
					if !ok {
						sources = []any{val}
					}
					for _, s := range sources {
						from, _ := s.(map[string]any)
						for k, v := range from {
							if _, ok := merged[k]; !ok {
								merged[k] = v
							}
						}
					}
				case key.Kind == yaml.ScalarNode:
					m[key.Value] = val
				default:
					m[fmt.Sprint(read(key))] = val
				}
			}
			maps.Copy(merged, m)
			out = merged
		default:
			tag := n.ShortTag()
			out = yamlRead{tag: tag, value: n.Value, ambiguous: tag == "!!str" && n.Style == 0 && !plainString(n.Value)}
		}
		seen[n] = out
		return out
	}
	return read(n)
}

// withoutKey returns tree, from readYAML, without the value at keys and
// with a mapping at every key above it.
func withoutKey(tree any, keys []string) any {
	m, _ := tree.(map[string]any)
	out := map[string]any{}
	maps.Copy(out, m)
	if len(keys) == 1 {
		delete(out, keys[0])
	} else {
		out[keys[0]] = withoutKey(out[keys[0]], keys[1:])
	}
	return out
}

// setScalar sets the scalar at keys below node, replacing whatever is in
// the way. Of duplicate keys it sets the last, which is the one read.
func setScalar(node *yaml.Node, keys []string, v yamlValue) {
	for i, k := range keys {
		var val *yaml.Node
		for j := 0; j+1 < len(node.Content); j += 2 {
			if key := node.Content[j]; key.Kind == yaml.ScalarNode && key.Value == k {
				val = node.Content[j+1]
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
