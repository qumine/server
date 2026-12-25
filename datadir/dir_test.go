package datadir

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestVolumeReads(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.WriteFile("settings", []byte("test"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("settings", filepath.Join(dir, "current")); err != nil {
		t.Fatal(err)
	}
	if b, err := ReadRegular(d.Root(), "current", 4); err != nil || string(b) != "test" {
		t.Fatalf("relative link: %q %v", b, err)
	}
	if _, err := ReadRegular(d.Root(), "current", 3); err == nil {
		t.Fatal("accepted oversized config")
	}

	if err := d.Root().Mkdir(StateDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, StateDir, "state.json"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.LoadState("state.json", new(struct{})); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("non-regular journal: %v", err)
	}
}
