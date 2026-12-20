package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v4"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/props"
)

// maxConfigFile bounds a configuration file the runtime edits.
const maxConfigFile = datadir.MaxConfigBytes

// ConfigError is a configuration file whose keys cannot be set.
type ConfigError struct {
	Path string
	Err  error
}

func (e *ConfigError) Error() string { return e.Path + ": " + e.Err.Error() }
func (e *ConfigError) Unwrap() error { return e.Err }

// ApplyConfigs sets the keys of files in d, in order, under the volume's
// write lock. A missing file is created; the other keys, their order and
// comments are kept (YAML files are re-indented), and a file is written
// only when that changes it. The path is checked again here: it must be
// one runtimev1.ConfigPathAllowed allows, not in the runtime's state
// directory, not through a symbolic link, and not a file owned reports
// (files the runtime installs, such as addons and modpack files). The
// first file that fails stops with a *ConfigError.
func ApplyConfigs(d *datadir.Dir, files []runtimev1.ConfigFile, owned func(path string) bool) error {
	return d.Update(func() error {
		for _, f := range files {
			if err := applyConfig(d, f, owned); err != nil {
				return &ConfigError{Path: f.Path, Err: err}
			}
		}
		return nil
	})
}

func applyConfig(d *datadir.Dir, f runtimev1.ConfigFile, owned func(string) bool) error {
	if !runtimev1.ConfigPathAllowed(f.Path, f.Format) {
		return fmt.Errorf("not a %s configuration file the runtime may set", f.Format)
	}
	if err := d.AdmitConfig(f.Path); err != nil {
		return err
	}
	if owned != nil && owned(f.Path) {
		return errors.New("is installed by the runtime")
	}
	data, exists, err := readConfig(d.Root(), f.Path)
	if err != nil {
		return err
	}
	var out []byte
	switch f.Format {
	case runtimev1.ConfigFormatProperties:
		out = setProperties(data, f.Set)
	case runtimev1.ConfigFormatYAML:
		values := make([]yamlValue, 0, len(f.Set))
		for _, k := range f.Set {
			values = append(values, yamlScalar(k.Key, k.Value))
		}
		out, err = setYAML(data, values)
	case runtimev1.ConfigFormatHOCON:
		out, err = setHOCON(data, f.Set)
	default:
		err = fmt.Errorf("unknown format %q", f.Format)
	}
	if err != nil {
		return err
	}
	if exists && bytes.Equal(out, data) {
		return nil
	}
	return writeConfig(d, f.Path, out)
}

// Never commit a rendered file that the next start cannot read.
func writeConfig(d *datadir.Dir, name string, data []byte) error {
	if len(data) > maxConfigFile {
		return fmt.Errorf("rendered %s is larger than %d MiB", name, maxConfigFile>>20)
	}
	return d.WriteFile(name, data, 0644)
}

// readConfig reads the file at name, relative to root; exists is false
// when it or one of its folders is missing. A symbolic link anywhere on the
// path fails, so the runtime never edits a file elsewhere.
func readConfig(root *os.Root, name string) (data []byte, exists bool, err error) {
	parts := strings.Split(name, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		fi, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			return nil, false, fmt.Errorf("%s is a symbolic link", p)
		case i < len(parts)-1 && !fi.IsDir():
			return nil, false, fmt.Errorf("%s is not a folder", p)
		case i == len(parts)-1 && !fi.Mode().IsRegular():
			return nil, false, errors.New("is not a regular file")
		}
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	data, err = io.ReadAll(io.LimitReader(file, maxConfigFile+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxConfigFile {
		return nil, false, fmt.Errorf("larger than %d MiB", maxConfigFile>>20)
	}
	return data, true, nil
}

// setProperties sets keys in a .properties file: every entry of a key is
// replaced in place, missing keys are appended, and every other line is
// kept as it is.
func setProperties(data []byte, keys []runtimev1.ConfigKey) []byte {
	entry := func(k runtimev1.ConfigKey) string {
		var p props.Properties
		p.Set(k.Key, k.Value)
		return strings.TrimSuffix(string(p.Bytes()), "\n")
	}
	set := make([]bool, len(keys))
	var out bytes.Buffer
	lines := physicalLines(data)
	for i := 0; i < len(lines); i++ {
		group := lines[i]
		body := strings.TrimLeft(trimEOL(group), " \t\f")
		if body != "" && body[0] != '#' && body[0] != '!' {
			// A logical line continues while it ends in an odd number of
			// backslashes.
			start := i
			for endsInBackslash(trimEOL(lines[i])) && i+1 < len(lines) {
				i++
			}
			group = strings.Join(lines[start:i+1], "")
			parsed := props.Parse([]byte(group))
			if j := indexKey(parsed, keys); j >= 0 {
				out.WriteString(entry(keys[j]) + eolOf(group))
				set[j] = true
				continue
			}
		}
		out.WriteString(group)
	}
	for j, k := range keys {
		if set[j] {
			continue
		}
		if out.Len() > 0 && !bytes.HasSuffix(out.Bytes(), []byte("\n")) {
			out.WriteByte('\n')
		}
		out.WriteString(entry(k) + "\n")
	}
	return out.Bytes()
}

// indexKey returns the index of the key in keys that the one-entry p sets,
// or -1.
func indexKey(p *props.Properties, keys []runtimev1.ConfigKey) int {
	for j, k := range keys {
		if _, ok := p.Get(k.Key); ok {
			return j
		}
	}
	return -1
}

// physicalLines splits data after each "\n", "\r\n" or "\r", keeping the
// line endings.
func physicalLines(data []byte) []string {
	var out []string
	s, start := string(data), 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\n':
			out = append(out, s[start:i+1])
			start = i + 1
		case '\r':
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
			out = append(out, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func trimEOL(line string) string { return strings.TrimRight(line, "\r\n") }

func eolOf(line string) string { return line[len(trimEOL(line)):] }

func endsInBackslash(line string) bool {
	n := 0
	for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}

// scalarNumber is a number as configs read it: an integer or a decimal
// fraction, no exponent or other notation, so that YAML 1.1 (SnakeYAML),
// YAML 1.2 and HOCON all read the same number.
var scalarNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)

// yamlScalar is a value as YAML gets it: a number or boolean when the
// literal reads as one, else a string, in double quotes unless every YAML
// version reads it plain as that string ("yes" is a boolean in YAML 1.1).
func yamlScalar(key, lit string) yamlValue {
	v := yamlValue{Key: key, Value: lit}
	switch m := scalarNumber.FindStringSubmatch(lit); {
	case lit == "true" || lit == "false":
		v.Tag = "!!bool"
	case m != nil && m[2] == "":
		v.Tag = "!!int"
	case m != nil:
		v.Tag = "!!float"
	case plainString(lit):
		v.Tag = "!!str"
	default:
		v.Tag, v.Style = "!!str", yaml.DoubleQuotedStyle
	}
	return v
}

// hoconValue is a value as HOCON gets it: a number or boolean when the
// literal reads as one, else a quoted string.
func hoconValue(lit string) string {
	if lit == "true" || lit == "false" || scalarNumber.MatchString(lit) {
		return lit
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(lit) // a string always encodes
	return strings.TrimSuffix(b.String(), "\n")
}

// setHOCON sets top-level keys in a HOCON file: the first line at the top
// level that sets a key (key: or key =, the key quoted or not) is replaced,
// with the lines of a value that continues over several lines; a missing
// key is appended. A file wrapped in root braces keeps them. Nested keys,
// comments and other lines are kept.
func setHOCON(data []byte, keys []runtimev1.ConfigKey) ([]byte, error) {
	text := string(data)
	for _, k := range keys {
		sc, err := scanHOCON(text)
		if err != nil {
			return nil, err
		}
		entry := k.Key + ": " + hoconValue(k.Value)
		re := regexp.MustCompile(`^[ \t]*(?:"` + regexp.QuoteMeta(k.Key) + `"|` + regexp.QuoteMeta(k.Key) + `)[ \t]*[:=]`)
		replaced := false
		for i, l := range sc.lines {
			line := text[l.start:l.end]
			if l.depth != sc.base || l.inString || !re.MatchString(line) {
				continue
			}
			j := i
			for j < len(sc.lines) && (sc.lines[j].endDepth != sc.base || sc.lines[j].endInString) {
				j++
			}
			if j == len(sc.lines) {
				return nil, fmt.Errorf("cannot replace the value of %s", k.Key)
			}
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			end := sc.lines[j].end
			if strings.HasSuffix(text[:end], "\r") {
				end--
			}
			text = text[:l.start] + indent + entry + text[end:]
			replaced = true
			break
		}
		if replaced {
			continue
		}
		at := len(text)
		if sc.base == 1 {
			at = sc.rootClose
		}
		prefix := ""
		if at > 0 && text[at-1] != '\n' {
			prefix = "\n"
		}
		text = text[:at] + prefix + entry + "\n" + text[at:]
	}
	return []byte(text), nil
}

// hoconLine is one line of a HOCON file: [start, end) without its "\n",
// the brace depth and whether a multi-line string is open at its start
// and at its end.
type hoconLine struct {
	start, end            int
	depth, endDepth       int
	inString, endInString bool
}

type hoconScan struct {
	lines []hoconLine
	// base is the depth of the top level: 1 in a file wrapped in root
	// braces, whose closing brace is at rootClose.
	base, rootClose int
}

// scanHOCON tracks the depth of braces and brackets outside strings and
// comments, line by line. It fails on a file whose braces, brackets or
// strings do not close.
func scanHOCON(text string) (hoconScan, error) {
	var sc hoconScan
	sc.rootClose = -1
	depth, triple, quote, comment, significant := 0, false, false, false, false
	line := hoconLine{}
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\n' {
			comment, quote = false, false
			line.end, line.endDepth, line.endInString = i, depth, triple
			sc.lines = append(sc.lines, line)
			line = hoconLine{start: i + 1, depth: depth, inString: triple}
			continue
		}
		switch {
		case comment:
		case triple:
			if strings.HasPrefix(text[i:], `"""`) {
				triple = false
				i += 2
			}
		case quote:
			if c == '\\' && i+1 < len(text) && text[i+1] != '\n' {
				i++
			} else if c == '"' {
				quote = false
			}
		case c == '#' || strings.HasPrefix(text[i:], "//"):
			comment = true
		case strings.HasPrefix(text[i:], `"""`):
			triple, significant = true, true
			i += 2
		case c == '"':
			quote, significant = true, true
		case c == '{' || c == '[':
			if !significant && c == '{' {
				sc.base = 1
			} else if !significant {
				return sc, errors.New("the top level is not an object")
			}
			significant = true
			depth++
		case c == '}' || c == ']':
			depth--
			if depth < 0 {
				return sc, errors.New("unbalanced braces")
			}
			if depth == 0 && sc.base == 1 && sc.rootClose < 0 {
				sc.rootClose = i
			}
		case c != ' ' && c != '\t' && c != '\r':
			significant = true
		}
	}
	line.end, line.endDepth, line.endInString = len(text), depth, triple
	sc.lines = append(sc.lines, line)
	if depth != 0 || triple || quote {
		return sc, errors.New("unbalanced braces or an unterminated string")
	}
	if sc.base == 1 && strings.TrimSpace(stripHOCONComments(text[sc.rootClose+1:])) != "" {
		return sc, errors.New("content after the root braces")
	}
	return sc, nil
}

// stripHOCONComments drops # and // comments from text that holds no
// strings.
func stripHOCONComments(text string) string {
	var b strings.Builder
	for l := range strings.SplitSeq(text, "\n") {
		if i := strings.Index(l, "#"); i >= 0 {
			l = l[:i]
		}
		if i := strings.Index(l, "//"); i >= 0 {
			l = l[:i]
		}
		b.WriteString(l)
	}
	return b.String()
}
