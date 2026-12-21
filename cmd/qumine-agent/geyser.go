package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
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

func runGeyser(userAgent string) error {
	auth := os.Getenv("GEYSER_JAVA_AUTH_TYPE")
	if auth != "online" && auth != "floodgate" {
		return errors.New("Geyser requires online or floodgate authentication")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	ctx, stop := context.WithTimeout(ctx, 10*time.Minute)
	defer stop()
	if err := os.Chdir("/tmp"); err != nil {
		return err
	}
	client := dist.Client{UserAgent: userAgent, DownloadProxy: os.Getenv(runtimev1.EnvDownloadProxy)}
	jar, err := client.PrepareGeyser(ctx, "/tmp", os.Getenv("QUMINE_GEYSER_URL"), os.Getenv("QUMINE_GEYSER_CHECKSUM"))
	if err != nil {
		return fmt.Errorf("preparing Geyser: %w", err)
	}
	if auth == "floodgate" {
		if err := copyFloodgateKey(ctx, "/floodgate"); err != nil {
			return fmt.Errorf("waiting for this server's Floodgate key: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	java := jvm.Java()
	return syscall.Exec(java, []string{java, "-Xms64m", "-Xmx384m", "-XX:ActiveProcessorCount=2", "-Duser.home=/tmp", "-jar", jar, "nogui"}, os.Environ())
}
