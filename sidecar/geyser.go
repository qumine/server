package sidecar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"syscall"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/dist"
)

// Only copy a regular key file from the current world's Floodgate directory.
// Do not mount the game volume or a shared fleet key in the translator.
func copyFloodgateKey(ctx context.Context, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for {
		info, err := root.Lstat("key.pem")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// Floodgate generates a 16-byte key. Wait through partial writes.
		const size = 16
		if err == nil && (!info.Mode().IsRegular() || info.Size() > size) {
			return errors.New("invalid Floodgate key file")
		}
		if err == nil && info.Size() == size {
			f, err := root.OpenFile("key.pem", os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			data, err := io.ReadAll(io.LimitReader(f, size+1))
			f.Close()
			if err != nil {
				return err
			}
			if len(data) != size {
				return errors.New("invalid Floodgate key size")
			}
			return os.WriteFile("key.pem", data, 0600)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// RunGeyser keeps Geyser running until ctx ends. It only fails on an
// invalid setup.
func RunGeyser(ctx context.Context, userAgent string, log *slog.Logger) error {
	auth := os.Getenv("GEYSER_JAVA_AUTH_TYPE")
	if auth != "online" && auth != "floodgate" {
		return errors.New("Geyser requires online or floodgate authentication")
	}
	if err := os.Chdir("/tmp"); err != nil {
		return err
	}
	supervise(ctx, log, "Geyser stopped, Bedrock players cannot join", func(ctx context.Context) error { return startGeyser(ctx, userAgent, auth) })
	return nil
}

func startGeyser(ctx context.Context, userAgent, auth string) error {
	prepare, stop := context.WithTimeout(ctx, 10*time.Minute)
	defer stop()
	client := dist.Client{UserAgent: userAgent, DownloadProxy: os.Getenv(runtimev1.EnvDownloadProxy)}
	jar, err := client.PrepareGeyser(prepare, "/tmp", os.Getenv("QUMINE_GEYSER_URL"), os.Getenv("QUMINE_GEYSER_CHECKSUM"))
	if err != nil {
		return fmt.Errorf("preparing Geyser: %w", err)
	}
	if auth == "floodgate" {
		if err := copyFloodgateKey(prepare, "/floodgate"); err != nil {
			return fmt.Errorf("waiting for this server's Floodgate key: %w", err)
		}
	}
	if err := runJava(ctx, "-Xms64m", "-Xmx384m", "-XX:ActiveProcessorCount=2", "-Duser.home=/tmp", "-jar", jar, "nogui"); err != nil {
		return err
	}
	return errors.New("Geyser exited")
}
