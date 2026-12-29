// Package props reads and writes java.util.Properties files such as
// server.properties, following Properties.load and
// Properties.store(OutputStream). Everything outside printable ASCII is
// written as \uXXXX, so the file reads back the same whether Minecraft
// loads it as ISO-8859-1 or as UTF-8.
package props

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Properties are key/value pairs in file order. The zero value is empty.
type Properties struct {
	keys []string
	m    map[string]string
	// repeated are the keys a parsed file had more than once.
	repeated map[string]bool
}

func (p *Properties) Get(key string) (string, bool) {
	v, ok := p.m[key]
	return v, ok
}

// Repeated reports whether the parsed file had key more than once. The last
// value counts, as in Java.
func (p *Properties) Repeated(key string) bool { return p.repeated[key] }

// Set keeps the position of an existing key.
func (p *Properties) Set(key, value string) {
	if p.m == nil {
		p.m = map[string]string{}
	}
	if _, ok := p.m[key]; !ok {
		p.keys = append(p.keys, key)
	}
	p.m[key] = value
}

func (p *Properties) Delete(key string) {
	if _, ok := p.m[key]; !ok {
		return
	}
	delete(p.m, key)
	i := slices.Index(p.keys, key)
	p.keys = slices.Delete(p.keys, i, i+1)
}

// Parse reads valid UTF-8 as UTF-8 and anything else as ISO-8859-1, like
// Minecraft's loader. Malformed \u escapes are kept literally.
func Parse(data []byte) *Properties {
	var text string
	if utf8.Valid(data) {
		text = string(data)
	} else {
		r := make([]rune, len(data))
		for i, b := range data {
			r[i] = rune(b)
		}
		text = string(r)
	}
	p := new(Properties)
	lines := Lines(text)
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, "\r\n")
	}
	for i := 0; i < len(lines); i++ {
		line := strings.TrimLeft(lines[i], " \t\f")
		if line == "" || line[0] == '#' || line[0] == '!' {
			continue
		}
		for Continues(line) && i+1 < len(lines) {
			line = line[:len(line)-1] + strings.TrimLeft(lines[i+1], " \t\f")
			i++
		}
		if Continues(line) {
			line = line[:len(line)-1]
		}
		k, v := splitKeyValue(line)
		k = unescape(k)
		if _, ok := p.m[k]; ok {
			if p.repeated == nil {
				p.repeated = map[string]bool{}
			}
			p.repeated[k] = true
		}
		p.Set(k, unescape(v))
	}
	return p
}

// Lines splits s after each "\n", "\r\n" or "\r", keeping the line endings.
func Lines(s string) []string {
	var out []string
	start := 0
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

// Continues reports whether line, without its ending, goes on in the next one.
func Continues(line string) bool {
	n := 0
	for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}

// splitKeyValue splits a logical line at the first unescaped separator.
func splitKeyValue(line string) (string, string) {
	keyEnd := len(line)
	valueStart := len(line)
	hasSep := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '\\' {
			i++ // skip the escaped character
			continue
		}
		if c == '=' || c == ':' {
			keyEnd, valueStart, hasSep = i, i+1, true
			break
		}
		if c == ' ' || c == '\t' || c == '\f' {
			keyEnd, valueStart = i, i+1
			break
		}
	}
	// Skip whitespace, then at most one separator, then whitespace.
	for valueStart < len(line) && isWhite(line[valueStart]) {
		valueStart++
	}
	if !hasSep && valueStart < len(line) && (line[valueStart] == '=' || line[valueStart] == ':') {
		valueStart++
		for valueStart < len(line) && isWhite(line[valueStart]) {
			valueStart++
		}
	}
	return line[:keyEnd], line[valueStart:]
}

func isWhite(c byte) bool { return c == ' ' || c == '\t' || c == '\f' }

func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var units []uint16
	appendRune := func(r rune) {
		if r1, r2 := utf16.EncodeRune(r); r1 != utf8.RuneError {
			units = append(units, uint16(r1), uint16(r2))
		} else {
			units = append(units, uint16(r))
		}
	}
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r != '\\' || i+1 >= len(s) {
			appendRune(r)
			i += size
			continue
		}
		next := s[i+1]
		switch next {
		case 't':
			units = append(units, '\t')
		case 'n':
			units = append(units, '\n')
		case 'r':
			units = append(units, '\r')
		case 'f':
			units = append(units, '\f')
		case 'u':
			if i+6 <= len(s) {
				if v, err := strconv.ParseUint(s[i+2:i+6], 16, 16); err == nil {
					units = append(units, uint16(v))
					i += 6
					continue
				}
			}
			units = append(units, 'u') // malformed: keep literally
		default:
			r, n := utf8.DecodeRuneInString(s[i+1:])
			appendRune(r)
			i += 1 + n
			continue
		}
		i += 2
	}
	return string(utf16.Decode(units))
}

// escape escapes a key or value like Properties.store.
func escape(s string, isKey bool) string {
	var b strings.Builder
	first := true
	for _, u := range utf16.Encode([]rune(s)) {
		c := rune(u)
		switch {
		case c > 61 && c < 127:
			if c == '\\' {
				b.WriteString(`\\`)
			} else {
				b.WriteRune(c)
			}
		case c == ' ':
			if first || isKey {
				b.WriteString(`\ `)
			} else {
				b.WriteByte(' ')
			}
		case c == '\t':
			b.WriteString(`\t`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\f':
			b.WriteString(`\f`)
		case c == '=' || c == ':' || c == '#' || c == '!':
			b.WriteByte('\\')
			b.WriteRune(c)
		case c < 0x20 || c > 0x7e:
			fmt.Fprintf(&b, `\u%04X`, c)
		default:
			b.WriteRune(c)
		}
		first = false
	}
	return b.String()
}

// Bytes renders the file, preceded by comment lines.
func (p *Properties) Bytes(comments ...string) []byte {
	var b bytes.Buffer
	for _, c := range comments {
		b.WriteString("#" + c + "\n")
	}
	for _, k := range p.keys {
		b.WriteString(escape(k, true))
		b.WriteByte('=')
		b.WriteString(escape(p.m[k], false))
		b.WriteByte('\n')
	}
	return b.Bytes()
}
