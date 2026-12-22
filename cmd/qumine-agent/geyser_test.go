package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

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

// The sidecar must outlive Geyser, or a crash takes the Java server's Pod out
// of service too.
func TestGeyserRestartsInsideItsContainer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		var at []time.Duration
		supervise(ctx, slog.New(slog.DiscardHandler), "stopped", sidecarRetry, func(context.Context) error {
			at = append(at, time.Since(start))
			switch len(at) {
			case 7: // a run that lasted resets the pause
				time.Sleep(time.Hour)
			case 9:
				cancel()
			}
			return errors.New("crashed")
		})
		want := []time.Duration{
			0, 5 * time.Second, 15 * time.Second, 35 * time.Second, 75 * time.Second, 135 * time.Second, 195 * time.Second,
			time.Hour + 200*time.Second, time.Hour + 210*time.Second,
		}
		if !slices.Equal(at, want) {
			t.Fatalf("starts at %v, want %v", at, want)
		}
	})
}
