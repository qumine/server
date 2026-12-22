package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/jvm"
)

// blueMapDir holds the world, mounted read-only, and the rendered map.
const blueMapDir = "/bluemap"

// runBlueMap keeps the map renderer and its web server running beside the
// game, under the same rule as runGeyser: it never exits on a failure.
func runBlueMap(userAgent string, log *slog.Logger) error {
	if os.Getenv("QUMINE_BLUEMAP_ACCEPT_DOWNLOAD") != "true" {
		return errors.New("BlueMap downloads the Minecraft client, which needs QUMINE_BLUEMAP_ACCEPT_DOWNLOAD=true")
	}
	version := os.Getenv("QUMINE_BLUEMAP_MINECRAFT_VERSION")
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := os.Chdir(blueMapDir); err != nil {
		return err
	}
	supervise(ctx, log, "BlueMap stopped, the map is offline", sidecarRetry, func(ctx context.Context) error {
		return startBlueMap(ctx, userAgent, version)
	})
	return nil
}

// writeBlueMapConfig sets what differs from BlueMap's defaults. BlueMap adds
// the other files itself, with one map per vanilla dimension.
func writeBlueMapConfig(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for name, text := range map[string]string{
		"core.conf":   "accept-download: true\ndata: \"cache\"\nmetrics: false\n",
		"webapp.conf": "webroot: \"cache/web\"\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			return err
		}
	}
	return nil
}

// waitForWorld waits for a new world's first save. BlueMap refuses to load a
// world that does not exist.
func waitForWorld(ctx context.Context, level string) error {
	for {
		if _, err := os.Stat(level); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func startBlueMap(ctx context.Context, userAgent, version string) error {
	const config = "/tmp/config"
	if err := writeBlueMapConfig(config); err != nil {
		return err
	}
	prepare, stop := context.WithTimeout(ctx, 10*time.Minute)
	defer stop()
	client := dist.Client{UserAgent: userAgent, DownloadProxy: os.Getenv(runtimev1.EnvDownloadProxy)}
	jar, err := client.PrepareBlueMap(prepare, "/tmp")
	if err != nil {
		return fmt.Errorf("preparing BlueMap: %w", err)
	}
	if err := waitForWorld(ctx, "world/level.dat"); err != nil {
		return err
	}
	args := []string{"-Xms64m", "-Xmx640m", "-XX:ActiveProcessorCount=2", "-XX:+ExitOnOutOfMemoryError", "-Duser.home=/tmp", "-jar", jar, "-c", config, "-r", "-u", "-w"}
	if version != "" {
		args = append(args, "-v", version)
	}
	cmd := exec.CommandContext(ctx, jvm.Java(), args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	// Let BlueMap save its progress before the Pod's grace period ends.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
	if err := cmd.Run(); err != nil {
		return err
	}
	return errors.New("BlueMap exited")
}
