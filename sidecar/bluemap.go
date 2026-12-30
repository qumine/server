package sidecar

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/fetch"
)

// blueMapDir holds the world, mounted read-only, and the rendered map.
const blueMapDir = "/bluemap"

// RunBlueMap keeps the map renderer and its web server running beside the
// game until ctx ends. It only fails on an invalid setup.
func RunBlueMap(ctx context.Context, userAgent string, log *slog.Logger) error {
	if os.Getenv("QUMINE_BLUEMAP_ACCEPT_DOWNLOAD") != "true" {
		return errors.New("BlueMap downloads the Minecraft client, which needs QUMINE_BLUEMAP_ACCEPT_DOWNLOAD=true")
	}
	version := os.Getenv("QUMINE_BLUEMAP_MINECRAFT_VERSION")
	if err := os.Chdir(blueMapDir); err != nil {
		return err
	}
	space := &disk{free: volume("cache")}
	supervise(ctx, log, "BlueMap stopped, the map is offline", func(ctx context.Context) error {
		return startBlueMap(ctx, userAgent, version, space, log)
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
		// BlueMap's own file would log every request to the world's volume.
		"webserver.conf": "enabled: true\nwebroot: \"cache/web\"\nport: 8100\n",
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

// startBlueMap draws the map and serves it until BlueMap exits. While the
// volume is nearly full, it only serves what is drawn already.
func startBlueMap(ctx context.Context, userAgent, version string, space *disk, log *slog.Logger) error {
	const config = "/tmp/config"
	if err := writeBlueMapConfig(config); err != nil {
		return err
	}
	prepare, stop := context.WithTimeout(ctx, 10*time.Minute)
	defer stop()
	client := dist.Client{UserAgent: userAgent, DownloadProxy: os.Getenv(runtimev1.EnvDownloadProxy), Cache: fetch.NewCache(os.Getenv(runtimev1.EnvDownloadCache))}
	jar, err := client.PrepareBlueMap(prepare, "/tmp")
	if err != nil {
		return fmt.Errorf("preparing BlueMap: %w", err)
	}
	if err := waitForWorld(ctx, "world/level.dat"); err != nil {
		return err
	}
	return drawWithin(ctx, space, log, func(ctx context.Context, draw bool) error {
		return runJava(ctx, blueMapArgs(jar, config, version, draw)...)
	})
}

func blueMapArgs(jar, config, version string, draw bool) []string {
	args := []string{"-Xms64m", "-Xmx640m", "-XX:ActiveProcessorCount=2", "-XX:+ExitOnOutOfMemoryError", "-Duser.home=/tmp", "-jar", jar, "-c", config}
	if draw {
		args = append(args, "-r", "-u")
	}
	args = append(args, "-w")
	if version != "" {
		args = append(args, "-v", version)
	}
	return args
}

// drawWithin keeps BlueMap running, drawing only while space has room, and
// returns once it exits by itself.
func drawWithin(ctx context.Context, space *disk, log *slog.Logger, run func(ctx context.Context, draw bool) error) error {
	for {
		low := space.check()
		if low {
			log.Warn("the volume is nearly full, so BlueMap shows the map but draws nothing new until there is room")
		}
		changed, err := space.until(ctx, low, func(ctx context.Context) error { return run(ctx, !low) })
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case !changed && err != nil:
			return err
		case !changed:
			return errors.New("BlueMap exited")
		}
	}
}
