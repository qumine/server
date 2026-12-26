package world

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qumine/server/datadir"
)

// bedrockLevelDat is a level.dat as Bedrock writes it: little-endian, after
// a header of eight bytes.
func bedrockLevelDat(oldest ...int32) []byte {
	var b bytes.Buffer
	put := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	name := func(typ byte, n string) {
		b.WriteByte(typ)
		put(uint16(len(n)))
		b.WriteString(n)
	}
	list := func(n string, values ...int32) {
		name(tagList, n)
		b.WriteByte(tagInt)
		put(int32(len(values)))
		put(values)
	}
	put([2]int32{10, 0})
	name(tagCompound, "")
	name(tagCompound, "abilities")
	name(tagFloat, "flySpeed")
	put(float32(0.05))
	b.WriteByte(tagEnd)
	name(tagString, "LevelName")
	put(uint16(2))
	b.WriteString("hi")
	list("lastOpenedWithVersion", 1, 26, 71, 1, 0)
	list("MinimumCompatibleClientVersion", oldest...)
	b.WriteByte(tagEnd)
	return b.Bytes()
}

func TestCheckBedrockVersion(t *testing.T) {
	saved := bedrockLevelDat(1, 26, 70, 0, 0)
	for _, c := range []struct {
		name, game string
		level      []byte
		ok         bool
	}{
		{"same", "1.26.71.1", saved, true},
		{"newer", "1.27.0.2", saved, true},
		{"older hotfix the world allows", "1.26.70.3", saved, true},
		{"older", "1.26.51.1", saved, false},
		{"older major", "1.21.132.3", saved, false},
		{"no world", "1.21.132.3", nil, true},
		{"unreadable", "1.21.132.3", saved[:20], true},
		{"wrong length", "1.21.132.3", bedrockLevelDat(9), true},
	} {
		dir := t.TempDir()
		if c.level != nil {
			write(t, dir, map[string]string{"worlds/world/level.dat": string(c.level)})
		}
		if err := CheckBedrockVersion(dir, c.game); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestNormalizeBedrock(t *testing.T) {
	const imported = "worlds/My World"
	for name, c := range map[string]struct {
		worlds     []string
		properties string
		old, err   string
	}{
		"managed":             {worlds: []string{"worlds/world"}, properties: "level-name=world"},
		"only world":          {worlds: []string{imported}, old: imported},
		"named":               {worlds: []string{imported, "worlds/Other"}, properties: "# x\r\nlevel-name=My World\r\n", old: imported},
		"beside other files":  {worlds: []string{"My World"}, old: "My World"},
		"ambiguous":           {worlds: []string{imported, "worlds/Other"}, err: "several Bedrock worlds"},
		"destination exists":  {worlds: []string{imported, "worlds/world"}, properties: "level-name=My World", err: "exists too"},
		"name outside worlds": {worlds: []string{imported}, properties: "level-name=../My World", old: imported},
	} {
		dir := t.TempDir()
		files := map[string]string{}
		for _, w := range c.worlds {
			files[w+"/level.dat"], files[w+"/db/CURRENT"] = w, "x"
		}
		if c.properties != "" {
			files["server.properties"] = c.properties
		}
		write(t, dir, files)
		old, err := NormalizeLevelName(dir)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: %v, want %q", name, err, c.err)
			}
			for _, w := range c.worlds {
				if !datadir.Exists(filepath.Join(dir, w, "level.dat")) {
					t.Errorf("%s: moved %s", name, w)
				}
			}
			continue
		}
		want := c.old
		if want == "" {
			want = "worlds/world"
		}
		b, readErr := os.ReadFile(filepath.Join(dir, "worlds/world/level.dat"))
		if err != nil || readErr != nil || old != c.old || string(b) != want {
			t.Errorf("%s: from %q, %v; worlds/world is %q, %v", name, old, err, b, readErr)
		}
	}
	// A Java server keeps its world, whatever else is in its folder.
	dir := t.TempDir()
	write(t, dir, map[string]string{"survival/level.dat": "java", "worlds/x/level.dat": "x", "worlds/x/db/CURRENT": "x"})
	if old, err := NormalizeLevelName(dir); err != nil || old != "survival" {
		t.Errorf("Java: %q, %v", old, err)
	}
}

func FuzzMinimumVersion(f *testing.F) {
	f.Add(bedrockLevelDat(1, 26, 70, 0, 0))
	f.Fuzz(func(_ *testing.T, data []byte) {
		_, _ = minimumVersion(bytes.NewReader(data))
	})
}
