package world

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	tagEnd       = 0
	tagByte      = 1
	tagShort     = 2
	tagInt       = 3
	tagLong      = 4
	tagFloat     = 5
	tagDouble    = 6
	tagByteArray = 7
	tagString    = 8
	tagList      = 9
	tagCompound  = 10
	tagIntArray  = 11
	tagLongArray = 12
)

// maxDepth is Minecraft's own nesting limit.
const maxDepth = 512

const maxSize = 64 << 20

// errNoTag: Java worlds from before Minecraft 1.9 have no Data.DataVersion.
var errNoTag = errors.New("level.dat has no such tag")

// dataVersion returns Data.DataVersion of a level.dat, gzipped or not. It
// streams and skips everything else, so a hostile file cannot make it
// allocate large buffers.
func dataVersion(r io.Reader) (int32, error) {
	br := bufio.NewReader(r)
	head, _ := br.Peek(2)
	var src io.Reader = br
	if bytes.Equal(head, []byte{0x1f, 0x8b}) {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return 0, err
		}
		defer gz.Close()
		src = gz
	}
	d := &decoder{r: bufio.NewReader(io.LimitReader(src, maxSize)), order: binary.BigEndian}
	if err := d.root(); err != nil {
		return 0, err
	}
	if err := d.find(tagCompound, "Data", 1); err != nil {
		return 0, err
	}
	if err := d.find(tagInt, "DataVersion", 2); err != nil {
		return 0, err
	}
	return d.i32()
}

// decoder reads Java's big-endian NBT, or Bedrock's little-endian one.
type decoder struct {
	r     *bufio.Reader
	order binary.ByteOrder
}

func (d *decoder) root() error {
	typ, err := d.r.ReadByte()
	if err != nil {
		return err
	}
	if typ != tagCompound {
		return fmt.Errorf("root tag is type %d, not a compound", typ)
	}
	return d.skipString()
}

// find skips the tags of a compound up to the payload of the named one.
func (d *decoder) find(typ byte, name string, depth int) error {
	for {
		t, n, err := d.tagHeader()
		if err != nil {
			return err
		}
		if t == tagEnd {
			return errNoTag
		}
		if t == typ && n == name {
			return nil
		}
		if err := d.skip(t, depth); err != nil {
			return err
		}
	}
}

func (d *decoder) tagHeader() (byte, string, error) {
	typ, err := d.r.ReadByte()
	if err != nil {
		return 0, "", unexpected(err)
	}
	if typ == tagEnd {
		return tagEnd, "", nil
	}
	n, err := d.u16()
	if err != nil {
		return 0, "", err
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(d.r, buf); err != nil {
		return 0, "", unexpected(err)
	}
	return typ, string(buf), nil
}

func (d *decoder) u16() (uint16, error) {
	var b [2]byte
	if _, err := io.ReadFull(d.r, b[:]); err != nil {
		return 0, unexpected(err)
	}
	return d.order.Uint16(b[:]), nil
}

func (d *decoder) i32() (int32, error) {
	var b [4]byte
	if _, err := io.ReadFull(d.r, b[:]); err != nil {
		return 0, unexpected(err)
	}
	return int32(d.order.Uint32(b[:])), nil
}

func (d *decoder) discard(n int64) error {
	if _, err := io.CopyN(io.Discard, d.r, n); err != nil {
		return unexpected(err)
	}
	return nil
}

func (d *decoder) skipString() error {
	n, err := d.u16()
	if err != nil {
		return err
	}
	return d.discard(int64(n))
}

func (d *decoder) length() (int64, error) {
	n, err := d.i32()
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("negative length %d", n)
	}
	return int64(n), nil
}

// skipArray skips a length and that many elements of size bytes.
func (d *decoder) skipArray(size int64) error {
	n, err := d.length()
	if err != nil {
		return err
	}
	return d.discard(n * size)
}

// scalarSize is the payload size of a fixed-size tag, or 0.
func scalarSize(typ byte) int64 {
	switch typ {
	case tagByte:
		return 1
	case tagShort:
		return 2
	case tagInt, tagFloat:
		return 4
	case tagLong, tagDouble:
		return 8
	}
	return 0
}

func (d *decoder) skip(typ byte, depth int) error {
	if depth > maxDepth {
		return errors.New("nesting too deep")
	}
	if size := scalarSize(typ); size > 0 {
		return d.discard(size)
	}
	switch typ {
	case tagByteArray:
		return d.skipArray(1)
	case tagIntArray:
		return d.skipArray(4)
	case tagLongArray:
		return d.skipArray(8)
	case tagString:
		return d.skipString()
	case tagList:
		elem, err := d.r.ReadByte()
		if err != nil {
			return unexpected(err)
		}
		if size := scalarSize(elem); size > 0 {
			return d.skipArray(size)
		}
		n, err := d.length()
		if err != nil || elem == tagEnd {
			return err
		}
		for range n {
			if err := d.skip(elem, depth+1); err != nil {
				return err
			}
		}
		return nil
	case tagCompound:
		for {
			t, _, err := d.tagHeader()
			if err != nil {
				return err
			}
			if t == tagEnd {
				return nil
			}
			if err := d.skip(t, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown tag type %d", typ)
	}
}

func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
