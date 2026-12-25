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
	"slices"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v4"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/props"
)

const maxConfigFile = datadir.MaxConfigBytes

// ApplyConfigs sets the keys of files in d, in order, under the volume's
// write lock. A missing file is created; the other keys, their order and
// comments are kept (a changed YAML file is re-indented), and a file is
// written only when that changes it. The path is checked again here: it must be
// one runtimev1.ConfigPathAllowed allows, not in the runtime's state
// directory, not through a symbolic link, and not a file owned reports
// (files the runtime installs, such as addons and modpack files). The
// first file that fails stops with an error that names it.
func ApplyConfigs(d *datadir.Dir, files []runtimev1.ConfigFile, owned func(path string) bool) error {
	return d.Update(func() error {
		for _, f := range files {
			if err := applyConfig(d, f, owned); err != nil {
				return fmt.Errorf("%s: %w", f.Path, err)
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
	lines := props.Lines(string(data))
	for i := 0; i < len(lines); i++ {
		group := lines[i]
		body := strings.TrimLeft(trimEOL(group), " \t\f")
		if body != "" && body[0] != '#' && body[0] != '!' {
			// A logical line continues while it ends in an odd number of
			// backslashes.
			start := i
			for props.Continues(trimEOL(lines[i])) && i+1 < len(lines) {
				i++
			}
			group = strings.Join(lines[start:i+1], "")
			parsed := props.Parse([]byte(group))
			if j := slices.IndexFunc(keys, func(k runtimev1.ConfigKey) bool { _, ok := parsed.Get(k.Key); return ok }); j >= 0 {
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

func trimEOL(line string) string { return strings.TrimRight(line, "\r\n") }

func eolOf(line string) string { return line[len(trimEOL(line)):] }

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

// setHOCON sets top-level keys in a HOCON file. Later fields override
// earlier ones, so the last field that sets a key (key: or key =, the key
// quoted or not) is replaced. A key that is missing, or last set in another
// form (key {, key += or key.nested), is appended. A file wrapped in root
// braces keeps them. Nested keys, comments and other fields are kept, also
// on the same line.
func setHOCON(data []byte, keys []runtimev1.ConfigKey) ([]byte, error) {
	text := string(data)
	for _, k := range keys {
		sc, err := scanHOCON(text)
		if err != nil {
			return nil, err
		}
		entry := k.Key + ": " + hoconValue(k.Value)
		name := regexp.QuoteMeta(k.Key)
		re := regexp.MustCompile(`^(?:"` + name + `"|` + name + `)[ \t]*(\+=|[:={.])`)
		replaced := false
		for i, f := range slices.Backward(sc.fields) {
			m := re.FindStringSubmatch(text[f.start:f.end])
			if m == nil {
				continue
			}
			if m[1] != ":" && m[1] != "=" {
				break
			}
			rest := text[f.end:]
			// The value may be on a later line, possibly after comments.
			if m[0] == text[f.start:f.end] && i+1 < len(sc.fields) {
				if v := sc.fields[i+1]; !hoconKey.MatchString(text[v.start:v.end]) {
					rest = strings.TrimRight(text[f.end:v.start], " \t") + text[v.end:]
				}
			}
			text = text[:f.start] + entry + rest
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

// hoconKey matches a field that starts with its key, not a bare value.
var hoconKey = regexp.MustCompile(`^("[^"\n]*"|[^"\s:={}\[\],]+)[ \t]*(\+=|[:={])`)

// hoconField is a top-level field, text[start:end], from its key to the end
// of its value. A value on a later line than its key is a field of its own.
type hoconField struct{ start, end int }

type hoconScan struct {
	fields []hoconField
	// base is the depth of the top level: 1 in a file wrapped in root
	// braces, whose closing brace is at rootClose.
	base, rootClose int
}

// scanHOCON finds the top-level fields, tracking the depth of braces and
// brackets outside strings and comments. It fails on a file whose braces,
// brackets or strings do not close.
func scanHOCON(text string) (hoconScan, error) {
	var sc hoconScan
	sc.rootClose = -1
	depth, triple, quote, comment, significant := 0, false, false, false, false
	field := hoconField{start: -1}
	endField := func() {
		if field.start >= 0 {
			sc.fields = append(sc.fields, field)
		}
		field.start = -1
	}
	for i := 0; i < len(text); i++ {
		c, at := text[i], i
		if c == '\n' {
			comment, quote = false, false
			if depth == sc.base && !triple {
				endField()
			}
			continue
		}
		switch {
		case comment:
			continue
		case triple:
			if strings.HasPrefix(text[i:], `"""`) {
				triple = false
				i += 2
				// More quotes belong to the string.
				for i+1 < len(text) && text[i+1] == '"' {
					i++
				}
			}
		case quote:
			if c == '\\' && i+1 < len(text) && text[i+1] != '\n' {
				i++
			} else if c == '"' {
				quote = false
			}
		case c == '#' || strings.HasPrefix(text[i:], "//"):
			comment = true
			continue
		case c == ' ' || c == '\t' || c == '\r':
			continue
		case c == ',' && depth == sc.base:
			endField()
			continue
		case strings.HasPrefix(text[i:], `"""`):
			triple = true
			i += 2
		case c == '"':
			quote = true
		case c == '{' || c == '[':
			depth++
			if !significant && c == '[' {
				return sc, errors.New("the top level is not an object")
			}
			if !significant {
				sc.base, significant = 1, true
				continue
			}
		case c == '}' || c == ']':
			depth--
			if depth < 0 {
				return sc, errors.New("unbalanced braces")
			}
			if depth == 0 && sc.base == 1 {
				endField()
				if sc.rootClose < 0 {
					sc.rootClose = i
				}
				continue
			}
		}
		significant = true
		if field.start < 0 {
			field.start = at
		}
		field.end = i + 1
	}
	endField()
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
