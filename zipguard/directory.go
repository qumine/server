// Package zipguard bounds archive/zip memory use before reading a directory.
package zipguard

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
)

// Zip record signatures and sizes (APPNOTE.TXT 4.3).
const (
	sigDirectoryHeader = 0x02014b50
	sigDirectoryEnd    = 0x06054b50
	sigDirectory64Loc  = 0x07064b50
	sigDirectory64End  = 0x06064b50
	directoryHeaderLen = 46
	directoryEndLen    = 22
	directory64LocLen  = 20
	directory64EndLen  = 56
)

// CheckJar applies the budget JARs and modpacks share. archive/zip loads
// the whole directory, about 200 bytes an entry plus its name, which must
// fit the runtime's 96 MiB memory limit.
func CheckJar(r io.ReaderAt, size int64) error {
	return Check(r, size, 150_000, 32<<20)
}

// Check refuses a zip whose central directory holds more than
// maxEntries records or maxDirectoryBytes, before archive/zip loads all of
// it into memory. It finds the directory as archive/zip does and counts
// the records it would read, from every start archive/zip might pick. A
// zip it cannot make sense of is left to archive/zip, which refuses it.
func Check(r io.ReaderAt, size, maxEntries, maxDirectoryBytes int64) error {
	eocd, ok := findDirectoryEnd(r, size)
	if !ok {
		return nil
	}
	var b [directoryEndLen]byte
	if _, err := r.ReadAt(b[:], eocd); err != nil {
		return nil
	}
	records := uint64(binary.LittleEndian.Uint16(b[10:]))
	dirSize := uint64(binary.LittleEndian.Uint32(b[12:]))
	dirOffset := uint64(binary.LittleEndian.Uint32(b[16:]))
	if records == 0xffff || dirSize == 0xffffffff || dirOffset == 0xffffffff {
		if p, ok := findDirectory64End(r, eocd); ok {
			var z [directory64EndLen]byte
			if _, err := r.ReadAt(z[:], p); err != nil || binary.LittleEndian.Uint32(z[:]) != sigDirectory64End {
				return nil
			}
			eocd = p
			records = binary.LittleEndian.Uint64(z[32:])
			dirSize = binary.LittleEndian.Uint64(z[40:])
			dirOffset = binary.LittleEndian.Uint64(z[48:])
		}
	}
	// archive/zip can reserve space for the declared records before scanning them.
	if records > uint64(maxEntries) {
		return fmt.Errorf("the zip has more than %d entries", maxEntries)
	}
	if dirSize > uint64(maxDirectoryBytes) {
		return fmt.Errorf("the zip's directory is larger than %d bytes", maxDirectoryBytes)
	}
	if dirOffset > 1<<62 {
		return nil
	}
	base := eocd - int64(dirSize) - int64(dirOffset)
	for _, start := range []int64{base + int64(dirOffset), int64(dirOffset)} {
		if start < 0 || start >= size {
			continue
		}
		if err := countRecords(r, start, size, maxEntries, maxDirectoryBytes); err != nil || base == 0 {
			return err
		}
	}
	return nil
}

// findDirectoryEnd returns the offset of the last end of central
// directory record in the zip's last 65 KiB whose comment fits.
func findDirectoryEnd(r io.ReaderAt, size int64) (int64, bool) {
	// JARs usually have no comment, so the record ends at EOF.
	var end [directoryEndLen]byte
	if size >= directoryEndLen {
		if _, err := r.ReadAt(end[:], size-directoryEndLen); err == nil && binary.LittleEndian.Uint32(end[:]) == sigDirectoryEnd && binary.LittleEndian.Uint16(end[20:]) == 0 {
			return size - directoryEndLen, true
		}
	}
	n := min(size, 65*1024)
	buf := make([]byte, n)
	if _, err := r.ReadAt(buf, size-n); err != nil && err != io.EOF {
		return 0, false
	}
	for i := len(buf) - directoryEndLen; i >= 0; i-- {
		if binary.LittleEndian.Uint32(buf[i:]) == sigDirectoryEnd {
			comment := int(binary.LittleEndian.Uint16(buf[i+directoryEndLen-2:]))
			if i+directoryEndLen+comment > len(buf) {
				return 0, false
			}
			return size - n + int64(i), true
		}
	}
	return 0, false
}

// findDirectory64End returns the offset of the zip64 end of central
// directory record its locator, right before the end record, points to.
func findDirectory64End(r io.ReaderAt, eocd int64) (int64, bool) {
	loc := eocd - directory64LocLen
	if loc < 0 {
		return 0, false
	}
	var b [directory64LocLen]byte
	if _, err := r.ReadAt(b[:], loc); err != nil || binary.LittleEndian.Uint32(b[:]) != sigDirectory64Loc {
		return 0, false
	}
	// Match archive/zip: only a single-disk locator selects ZIP64.
	if binary.LittleEndian.Uint32(b[4:]) != 0 || binary.LittleEndian.Uint32(b[16:]) != 1 {
		return 0, false
	}
	p := binary.LittleEndian.Uint64(b[8:])
	if p > 1<<62 {
		return 0, false
	}
	return int64(p), true
}

func countRecords(r io.ReaderAt, start, size, maxEntries, maxDirectoryBytes int64) error {
	br := bufio.NewReader(io.NewSectionReader(r, start, size-start))
	var h [directoryHeaderLen]byte
	var entries, bytes int64
	for {
		if _, err := io.ReadFull(br, h[:]); err != nil || binary.LittleEndian.Uint32(h[:]) != sigDirectoryHeader {
			return nil
		}
		rest := int64(binary.LittleEndian.Uint16(h[28:])) + int64(binary.LittleEndian.Uint16(h[30:])) + int64(binary.LittleEndian.Uint16(h[32:]))
		entries++
		bytes += directoryHeaderLen + rest
		switch {
		case entries > maxEntries:
			return fmt.Errorf("the zip has more than %d entries", maxEntries)
		case bytes > maxDirectoryBytes:
			return fmt.Errorf("the zip's directory is larger than %d bytes", maxDirectoryBytes)
		}
		if _, err := br.Discard(int(rest)); err != nil {
			return nil
		}
	}
}
