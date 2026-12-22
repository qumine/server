package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/jvm"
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

// sidecarRetry is the pause before a sidecar's process starts again. It
// doubles after each failure, up to sidecarRetryMax, and starts over after a
// run that lasted.
const (
	sidecarRetry    = 5 * time.Second
	sidecarRetryMax = time.Minute
)

// runGeyser keeps Geyser running until the Pod stops. A sidecar that exits
// makes the whole Pod unready, which would also cut off Java players, so a
// crash or a failed download is retried here instead.
func runGeyser(userAgent string, log *slog.Logger) error {
	auth := os.Getenv("GEYSER_JAVA_AUTH_TYPE")
	if auth != "online" && auth != "floodgate" {
		return errors.New("Geyser requires online or floodgate authentication")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := os.Chdir("/tmp"); err != nil {
		return err
	}
	supervise(ctx, log, "Geyser stopped, Bedrock players cannot join", sidecarRetry, func(ctx context.Context) error { return startGeyser(ctx, userAgent, auth) })
	return nil
}

func supervise(ctx context.Context, log *slog.Logger, stopped string, retry time.Duration, run func(context.Context) error) {
	wait := retry
	for {
		started := time.Now()
		err := run(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > sidecarRetryMax {
			wait = retry
		}
		log.Error(stopped, "err", err, "retryIn", wait.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, sidecarRetryMax)
	}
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
	cmd := exec.CommandContext(ctx, jvm.Java(), "-Xms64m", "-Xmx384m", "-XX:ActiveProcessorCount=2", "-Duser.home=/tmp", "-jar", jar, "nogui")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	// Let Geyser disconnect its players before the Pod's grace period ends.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
	if err := cmd.Run(); err != nil {
		return err
	}
	return errors.New("Geyser exited")
}
