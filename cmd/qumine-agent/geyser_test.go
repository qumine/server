package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGeyserPins(t *testing.T) {
	src, sum, err := geyserSource("", "")
	if err != nil || src != defaultGeyserURL || sum.Algorithm != "sha256" {
		t.Fatal("invalid default release", err)
	}
	for _, bad := range [][2]string{{src, ""}, {"", defaultGeyserSum}, {strings.Replace(src, "standalone", "spigot", 1), defaultGeyserSum}, {src + "?redirect=1", defaultGeyserSum}, {src, "sha256:ff"}} {
		if _, _, err := geyserSource(bad[0], bad[1]); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestWorldFloodgateKey(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	key := filepath.Join(dir, "key.pem")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(key, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("partial")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := copyFloodgateKey(ctx, dir); !errors.Is(err, context.Canceled) {
		t.Fatalf("partial key: %v", err)
	}
	const sample = "0123456789abcdef"
	write(sample)
	if err := copyFloodgateKey(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("key.pem")
	if err != nil || string(data) != sample {
		t.Fatal("key was not copied")
	}
	if err := os.Rename(key, key+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("key.pem.old", key); err != nil {
		t.Fatal(err)
	}
	if err := copyFloodgateKey(t.Context(), dir); err == nil {
		t.Fatal("accepted symlink")
	}
}
