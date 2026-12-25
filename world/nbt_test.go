package world

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"testing"
)

// Writer helpers to build NBT in tests.
type w struct{ bytes.Buffer }

func (b *w) name(typ byte, n string) {
	b.WriteByte(typ)
	_ = binary.Write(b, binary.BigEndian, uint16(len(n)))
	b.WriteString(n)
}
func (b *w) i32(v int32) { _ = binary.Write(b, binary.BigEndian, v) }

func levelDat(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/level.dat")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDataVersion(t *testing.T) {
	var uncompressed w
	uncompressed.name(tagCompound, "")
	uncompressed.name(tagCompound, "Data")
	uncompressed.name(tagInt, "DataVersion")
	uncompressed.i32(1343)
	uncompressed.WriteByte(tagEnd)
	uncompressed.WriteByte(tagEnd)
	var before19 w
	before19.name(tagCompound, "")
	before19.name(tagCompound, "Data")
	before19.name(tagInt, "version")
	before19.i32(19133)
	before19.WriteByte(tagEnd)
	before19.WriteByte(tagEnd)
	for name, c := range map[string]struct {
		data []byte
		want int32
		err  error
	}{
		"gzip":         {levelDat(t), 5023, nil},
		"uncompressed": {uncompressed.Bytes(), 1343, nil},
		"before 1.9":   {before19.Bytes(), 0, errNoDataVersion},
	} {
		if v, err := dataVersion(bytes.NewReader(c.data)); v != c.want || !errors.Is(err, c.err) {
			t.Errorf("%s: got %d, %v", name, v, err)
		}
	}
}

func TestDataVersionMalformed(t *testing.T) {
	full := levelDat(t)
	cases := map[string][]byte{
		"empty":        {},
		"not compound": {tagInt, 0, 0, 0, 0, 0, 1},
		"truncated gz": full[:len(full)/2],
	}
	var neg w
	neg.name(tagCompound, "")
	neg.name(tagCompound, "Data")
	neg.name(tagList, "x")
	neg.WriteByte(tagInt)
	neg.i32(-1)
	neg.name(tagInt, "DataVersion") // valid but for the length
	neg.i32(1)
	cases["negative length"] = neg.Bytes()
	var unk w
	unk.name(tagCompound, "")
	unk.name(tagCompound, "Data")
	unk.name(99, "x")
	unk.name(tagInt, "DataVersion") // valid but for the tag
	unk.i32(1)
	cases["unknown tag"] = unk.Bytes()
	var huge w
	huge.name(tagCompound, "")
	huge.name(tagCompound, "Data")
	huge.name(tagLongArray, "x")
	huge.i32(1 << 30)
	cases["huge array"] = huge.Bytes()
	var deep w
	deep.name(tagCompound, "")
	deep.name(tagCompound, "Data")
	deep.name(tagList, "deep")
	for range 1000 {
		deep.WriteByte(tagList)
		deep.i32(1)
	}
	deep.WriteByte(tagEnd)
	deep.i32(0)
	deep.name(tagInt, "DataVersion") // valid but for the depth
	deep.i32(1)
	cases["too deep"] = deep.Bytes()
	for name, data := range cases {
		if _, err := dataVersion(bytes.NewReader(data)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// FuzzDataVersion reads level.dat files from uploads and restores, which
// whoever runs the server controls.
func FuzzDataVersion(f *testing.F) {
	gz, err := os.ReadFile("testdata/level.dat")
	if err != nil {
		f.Fatal(err)
	}
	r, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		f.Fatal(err)
	}
	nbt, err := io.ReadAll(r)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(gz)
	f.Add(nbt)
	f.Fuzz(func(_ *testing.T, data []byte) {
		_, _ = dataVersion(bytes.NewReader(data))
	})
}
