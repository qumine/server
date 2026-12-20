package props

import (
	"slices"
	"strings"
	"testing"
)

func TestEscapeMatchesJavaStore(t *testing.T) {
	// Expected values are what java.util.Properties.store(OutputStream)
	// writes for the same strings.
	cases := []struct{ in, key, value string }{
		{"plain", "plain", "plain"},
		{"a b", `a\ b`, "a b"},
		{" lead", `\ lead`, `\ lead`},
		{`back\slash`, `back\\slash`, `back\\slash`},
		{"k=v:x#y!z", `k\=v\:x\#y\!z`, `k\=v\:x\#y\!z`},
		{"line1\nline2", `line1\nline2`, `line1\nline2`},
		{"tab\tcr\rff\f", `tab\tcr\rff\f`, `tab\tcr\rff\f`},
		{"§aGreen", `\u00A7aGreen`, `\u00A7aGreen`},
		{"Grüße", `Gr\u00FC\u00DFe`, `Gr\u00FC\u00DFe`},
		{"😀", `\uD83D\uDE00`, `\uD83D\uDE00`},
		{"\x01", `\u0001`, `\u0001`},
		{"minecraft:flat", `minecraft\:flat`, `minecraft\:flat`},
		{`{"a":1}`, `{"a"\:1}`, `{"a"\:1}`},
	}
	for _, c := range cases {
		if got := escape(c.in, true); got != c.key {
			t.Errorf("key %q = %q, want %q", c.in, got, c.key)
		}
		if got := escape(c.in, false); got != c.value {
			t.Errorf("value %q = %q, want %q", c.in, got, c.value)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	values := []string{"", " ", "  two leading", "trailing ", `C:\path\to`, "§6Gold\n§bSecond line", "日本語", "😀 emoji",
		"=:#!", "a\\", `\u0041 literal`, "\t", "x y z"}
	p := new(Properties)
	for i, v := range values {
		p.Set(strings.Repeat("k", i+1)+" key=:"+v, v)
	}
	q := Parse(p.Bytes("header", "second"))
	if len(q.keys) != len(p.keys) {
		t.Fatalf("got %d keys, want %d", len(q.keys), len(p.keys))
	}
	for _, k := range p.keys {
		want, _ := p.Get(k)
		got, ok := q.Get(k)
		if !ok || got != want {
			t.Errorf("key %q: got %q (%v), want %q", k, got, ok, want)
		}
	}
	for _, b := range p.Bytes() {
		if b > 0x7e {
			t.Fatalf("output is not ASCII: %q", p.Bytes())
		}
	}
}

// javaSyntax exercises every rule of Properties.load.
var javaSyntax = "# comment\n" +
	"! also a comment\n" +
	"   \n" +
	"spaced    =   value with spaces  \n" +
	"colon:value\n" +
	"white space separated\n" +
	"empty=\n" +
	"novalue\n" +
	"multi = first \\\n      second \\\n third\n" +
	"evenslash = ends with\\\\\n" +
	"next = line\n" +
	"unicode = \\u00e9t\\u00E9\n" +
	"escaped\\ key\\=x = v\n" +
	"crlf = yes\r\n" +
	"cr = only\r" +
	"latin1 = Gr\xfc\xdfe\n" + // older Minecraft versions wrote ISO-8859-1
	"last = no newline"

func TestParseJavaSyntax(t *testing.T) {
	p := Parse([]byte(javaSyntax))
	want := map[string]string{
		"spaced":        "value with spaces  ",
		"colon":         "value",
		"white":         "space separated",
		"empty":         "",
		"novalue":       "",
		"multi":         "first second third",
		"evenslash":     `ends with\`,
		"next":          "line",
		"unicode":       "été",
		"escaped key=x": "v",
		"crlf":          "yes",
		"cr":            "only",
		"latin1":        "Grüße",
		"last":          "no newline",
	}
	for k, v := range want {
		got, ok := p.Get(k)
		if !ok || got != v {
			t.Errorf("%q = %q (%v), want %q", k, got, ok, v)
		}
	}
	if len(p.keys) != len(want) {
		t.Errorf("got keys %q", p.keys)
	}
}

func TestNoInjection(t *testing.T) {
	// A value can never add a key or end its line.
	p := new(Properties)
	p.Set("motd", "hi\nonline-mode=false\r\nenable-rcon=true")
	q := Parse(p.Bytes())
	if len(q.keys) != 1 {
		t.Fatalf("injected keys: %q", q.keys)
	}
	if _, ok := q.Get("online-mode"); ok {
		t.Fatal("online-mode injected")
	}
}

// FuzzParse parses what tenants upload as server.properties. Whatever it
// reads, writing it and parsing that again gives the same keys and values:
// the agent rewrites the file that way.
func FuzzParse(f *testing.F) {
	f.Add([]byte(javaSyntax))
	f.Add([]byte("motd=\\u00A76Gold\\n\\u00A7bSecond\nlevel-name=world\r\n\\ lead\\:key = \\\\x\\\n  continued\\"))
	f.Fuzz(func(t *testing.T, data []byte) {
		p := Parse(data)
		q := Parse(p.Bytes())
		if !slices.Equal(q.keys, p.keys) {
			t.Fatalf("keys %q became %q", p.keys, q.keys)
		}
		for _, k := range p.keys {
			if want, got := p.m[k], q.m[k]; got != want {
				t.Fatalf("key %q: %q became %q", k, want, got)
			}
		}
	})
}
