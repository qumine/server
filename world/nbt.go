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

// errNoDataVersion: worlds from before Minecraft 1.9 have none.
var errNoDataVersion = errors.New("level.dat has no Data.DataVersion")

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
			return 0, fmt.Errorf("level.dat: %w", err)
		}
		defer gz.Close()
		src = gz
	}
	d := &decoder{r: bufio.NewReader(io.LimitReader(src, maxSize))}
	typ, err := d.byte()
	if err != nil {
		return 0, fmt.Errorf("level.dat: %w", err)
	}
	if typ != tagCompound {
		return 0, fmt.Errorf("level.dat: root tag is type %d, not a compound", typ)
	}
	if err := d.skipString(); err != nil {
		return 0, err
	}
	for {
		typ, name, err := d.tagHeader()
		if err != nil {
			return 0, err
		}
		if typ == tagEnd {
			return 0, errNoDataVersion
		}
		if typ == tagCompound && name == "Data" {
			break
		}
		if err := d.skip(typ, 1); err != nil {
			return 0, err
		}
	}
	for {
		typ, name, err := d.tagHeader()
		if err != nil {
			return 0, err
		}
		if typ == tagEnd {
			return 0, errNoDataVersion
		}
		if name == "DataVersion" && typ == tagInt {
			var v int32
			if err := binary.Read(d.r, binary.BigEndian, &v); err != nil {
				return 0, fmt.Errorf("level.dat: %w", err)
			}
			return v, nil
		}
		if err := d.skip(typ, 2); err != nil {
			return 0, err
		}
	}
}

type decoder struct {
	r *bufio.Reader
}

func (d *decoder) byte() (byte, error) { return d.r.ReadByte() }

func (d *decoder) tagHeader() (byte, string, error) {
	typ, err := d.byte()
	if err != nil {
		return 0, "", fmt.Errorf("level.dat: %w", unexpected(err))
	}
	if typ == tagEnd {
		return tagEnd, "", nil
	}
	n, err := d.u16()
	if err != nil {
		return 0, "", err
	}
	if n > 1024 {
		// Skipped without allocating; the names looked for are short.
		if _, err := d.r.Discard(int(n)); err != nil {
			return 0, "", fmt.Errorf("level.dat: %w", unexpected(err))
		}
		return typ, "", nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(d.r, buf); err != nil {
		return 0, "", fmt.Errorf("level.dat: %w", unexpected(err))
	}
	return typ, string(buf), nil
}

func (d *decoder) u16() (uint16, error) {
	var b [2]byte
	if _, err := io.ReadFull(d.r, b[:]); err != nil {
		return 0, fmt.Errorf("level.dat: %w", unexpected(err))
	}
	return binary.BigEndian.Uint16(b[:]), nil
}

func (d *decoder) i32() (int32, error) {
	var b [4]byte
	if _, err := io.ReadFull(d.r, b[:]); err != nil {
		return 0, fmt.Errorf("level.dat: %w", unexpected(err))
	}
	return int32(binary.BigEndian.Uint32(b[:])), nil
}

func (d *decoder) discard(n int64) error {
	if _, err := io.CopyN(io.Discard, d.r, n); err != nil {
		return fmt.Errorf("level.dat: %w", unexpected(err))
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
		return 0, fmt.Errorf("level.dat: negative length %d", n)
	}
	return int64(n), nil
}

func (d *decoder) skip(typ byte, depth int) error {
	if depth > maxDepth {
		return errors.New("level.dat: nesting too deep")
	}
	switch typ {
	case tagByte:
		return d.discard(1)
	case tagShort:
		return d.discard(2)
	case tagInt, tagFloat:
		return d.discard(4)
	case tagLong, tagDouble:
		return d.discard(8)
	case tagByteArray:
		n, err := d.length()
		if err != nil {
			return err
		}
		return d.discard(n)
	case tagIntArray:
		n, err := d.length()
		if err != nil {
			return err
		}
		return d.discard(n * 4)
	case tagLongArray:
		n, err := d.length()
		if err != nil {
			return err
		}
		return d.discard(n * 8)
	case tagString:
		return d.skipString()
	case tagList:
		elem, err := d.byte()
		if err != nil {
			return fmt.Errorf("level.dat: %w", unexpected(err))
		}
		n, err := d.length()
		if err != nil {
			return err
		}
		switch elem {
		case tagEnd:
			return nil
		case tagByte:
			return d.discard(n)
		case tagShort:
			return d.discard(n * 2)
		case tagInt, tagFloat:
			return d.discard(n * 4)
		case tagLong, tagDouble:
			return d.discard(n * 8)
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
		return fmt.Errorf("level.dat: unknown tag type %d", typ)
	}
}

func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
