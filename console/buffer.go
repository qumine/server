package console

import (
	"bytes"
	"slices"
	"sync"
	"unicode/utf8"
)

// maxLineBytes cuts overlong lines.
const maxLineBytes = 8 << 10

// Buffer is a ring of lines. As an io.Writer it holds a partial line until
// its newline arrives. The zero value keeps no history.
type Buffer struct {
	mu      sync.Mutex
	lines   []string
	start   int // index of the oldest line when full
	full    bool
	partial []byte
	// skipping drops the rest of a line cut at maxLineBytes.
	skipping bool
	subs     map[*Subscription]struct{}
	closed   bool
}

func NewBuffer(capacity int) *Buffer { return &Buffer{lines: make([]string, 0, capacity)} }

// Subscription receives new lines. C is closed when the buffer is closed
// or the subscriber fell too far behind.
type Subscription struct {
	C chan string
	b *Buffer
}

func (s *Subscription) Close() {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if _, ok := s.b.subs[s]; ok {
		delete(s.b.subs, s)
		close(s.C)
	}
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if b.skipping {
			if i < 0 {
				break
			}
			b.skipping = false
			p = p[i+1:]
			continue
		}
		if i < 0 {
			b.partial = append(b.partial, p...)
			if len(b.partial) > maxLineBytes {
				b.addLocked(string(cut(b.partial)))
				b.partial = b.partial[:0]
				b.skipping = true
			}
			break
		}
		b.partial = append(b.partial, p[:i]...)
		b.addLocked(string(cut(bytes.TrimSuffix(b.partial, []byte("\r")))))
		b.partial = b.partial[:0]
		p = p[i+1:]
	}
	return n, nil
}

// cut shortens a line to maxLineBytes without splitting a UTF-8 sequence.
func cut(line []byte) []byte {
	if len(line) <= maxLineBytes {
		return line
	}
	n := maxLineBytes
	for n > maxLineBytes-utf8.UTFMax && !utf8.RuneStart(line[n]) {
		n--
	}
	return line[:n]
}

func (b *Buffer) addLocked(line string) {
	switch {
	case cap(b.lines) == 0:
	case !b.full:
		b.lines = append(b.lines, line)
		b.full = len(b.lines) == cap(b.lines)
	default:
		b.lines[b.start] = line
		b.start = (b.start + 1) % len(b.lines)
	}
	for s := range b.subs {
		select {
		case s.C <- line:
		default:
			// Too slow: drop the subscriber rather than block the server.
			delete(b.subs, s)
			close(s.C)
		}
	}
}

// Tail returns the last n lines, oldest first.
func (b *Buffer) Tail(n int) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tailLocked(n)
}

func (b *Buffer) tailLocked(n int) []string {
	total := len(b.lines)
	if n > total {
		n = total
	}
	if n <= 0 {
		return nil
	}
	// A wrapped tail spans at most two contiguous parts of the ring.
	first := (b.start + total - n) % total
	end := min(total, first+n)
	return slices.Concat(b.lines[first:end], b.lines[:n-(end-first)])
}

// Subscribe returns the last n lines and a subscription to new ones,
// atomically, so no line is missed or duplicated.
func (b *Buffer) Subscribe(n, queue int) ([]string, *Subscription) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := &Subscription{C: make(chan string, queue), b: b}
	switch {
	case b.closed:
		close(s.C)
	case b.subs == nil:
		b.subs = map[*Subscription]struct{}{s: {}}
	default:
		b.subs[s] = struct{}{}
	}
	return b.tailLocked(n), s
}

// Close flushes a partial line and ends all subscriptions.
func (b *Buffer) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if len(b.partial) > 0 {
		b.addLocked(string(b.partial))
		b.partial = nil
	}
	b.closed = true
	for s := range b.subs {
		delete(b.subs, s)
		close(s.C)
	}
}
