package console

import (
	"math"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRingAndPartialLines(t *testing.T) {
	b := NewBuffer(3)
	_, _ = b.Write([]byte("one\ntw"))
	_, _ = b.Write([]byte("o\r\nthree\nfour\nfi"))
	if got := strings.Join(b.Tail(math.MaxInt), ","); got != "two,three,four" {
		t.Errorf("tail = %s", got)
	}
	if got := strings.Join(b.Tail(1), ","); got != "four" {
		t.Errorf("tail 1 = %s", got)
	}
	b.Close()
	if got := strings.Join(b.Tail(10), ","); got != "three,four,fi" {
		t.Errorf("after close = %s", got)
	}
}

func TestSubscribe(t *testing.T) {
	b := NewBuffer(10)
	_, _ = b.Write([]byte("old\n"))
	tail, sub := b.Subscribe(5, 10)
	if strings.Join(tail, ",") != "old" {
		t.Errorf("tail = %v", tail)
	}
	_, _ = b.Write([]byte("new\n"))
	if l := <-sub.C; l != "new" {
		t.Errorf("got %q", l)
	}
	sub.Close()
	sub.Close() // idempotent
	// A slow subscriber is dropped instead of blocking writers.
	_, slow := b.Subscribe(0, 1)
	for range 5 {
		_, _ = b.Write([]byte("x\n"))
	}
	n := 0
	for range slow.C {
		n++
	}
	if n != 1 {
		t.Errorf("slow subscriber got %d lines before being dropped", n)
	}
}

func TestLongLines(t *testing.T) {
	// "é" is two bytes, so the limit falls inside one.
	long := "a" + strings.Repeat("é", maxLineBytes)
	for _, c := range []struct {
		name   string
		writes []string
		next   string // the lines after the cut one
	}{
		{"terminated", []string{long + "\n"}, ""},
		{"unterminated", []string{long}, ""},
		// The rest of a cut line could pass for an answer to a command.
		{"split across writes", []string{long, "[12:00:00 INFO]: Saved the game\n", "next\n"}, "next"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := NewBuffer(10)
			for _, w := range c.writes {
				_, _ = b.Write([]byte(w))
			}
			b.Close()
			lines := b.Tail(10)
			if len(lines) == 0 {
				t.Fatal("no lines")
			}
			if l := lines[0]; len(l) > maxLineBytes || len(l) < maxLineBytes-3 || !utf8.ValidString(l) {
				t.Errorf("line of %d bytes, valid UTF-8: %v", len(l), utf8.ValidString(l))
			}
			if got := strings.Join(lines[1:], ","); got != c.next {
				t.Errorf("then %q, want %q", got, c.next)
			}
		})
	}
}
