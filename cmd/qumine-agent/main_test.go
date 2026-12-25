package main

import (
	"path/filepath"
	"testing"
)

// Package flag stops at the first argument that isn't a flag, so the flags
// after it would be ignored.
func TestLeftoverArguments(t *testing.T) {
	t.Setenv("QUMINE_TERMINATION_LOG", filepath.Join(t.TempDir(), "termination-log"))
	for _, args := range [][]string{
		{"check", "x", "--config=c.json"},
		{"run", "x", "--unresponsive-timeout=5m"},
		{"serve", "--no-server", "x"},
		{"job", "x", "--request=r.json"},
	} {
		if code := run(args); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}
