package sidecar

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// BlueMap fails for good on a world that does not exist yet.
func TestBlueMapWaitsForANewWorld(t *testing.T) {
	level := filepath.Join(t.TempDir(), "level.dat")
	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 1)
		go func() { done <- waitForWorld(t.Context(), level) }()
		time.Sleep(time.Minute)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("started without a world: %v", err)
		default:
		}
		if err := os.WriteFile(level, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestBlueMapNeedsAcceptance(t *testing.T) {
	t.Setenv("QUMINE_BLUEMAP_ACCEPT_DOWNLOAD", "")
	if err := RunBlueMap(t.Context(), "test", nil); err == nil || !strings.Contains(err.Error(), "QUMINE_BLUEMAP_ACCEPT_DOWNLOAD") {
		t.Fatalf("ran without the accepted download: %v", err)
	}
}
