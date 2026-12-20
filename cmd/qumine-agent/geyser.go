package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/qumine/server/fetch"
	"github.com/qumine/server/jvm"
)

// The sidecar gets its own empty working directory and no agent token.
// Exactly one publisher can supply its executable. A managed installation
// may override the release and digest together.
const (
	defaultGeyserURL = "https://download.geysermc.org/v2/projects/geyser/versions/2.12.2/builds/1344/downloads/standalone"
	defaultGeyserSum = "sha256:2de725806af53124e9847458dd70ad9d5fea91b6767b365a7da2a89ee891bb13"
)

var geyserURL = regexp.MustCompile(`^https://download\.geysermc\.org/v2/projects/geyser/versions/[0-9][0-9A-Za-z._+-]{0,63}/builds/[1-9][0-9]{0,9}/downloads/standalone$`)

func geyserSource(src, sum string) (string, fetch.Checksum, error) {
	if src == "" && sum == "" {
		src, sum = defaultGeyserURL, defaultGeyserSum
	}
	c, err := fetch.ParseChecksum(sum)
	if err != nil || c.Algorithm != "sha256" || !geyserURL.MatchString(src) {
		return "", fetch.Checksum{}, errors.New("expected a pinned Geyser Standalone release and SHA-256")
	}
	return src, c, nil
}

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
	src, sum, err := geyserSource(os.Getenv("QUMINE_GEYSER_URL"), os.Getenv("QUMINE_GEYSER_CHECKSUM"))
	if err != nil {
		return err
	}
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
	jar := filepath.Join("/tmp", sum.FileName()+".jar")
	if !sum.VerifyFile(jar) {
		d := fetch.Downloader{UserAgent: userAgent}
		tmp, _, err := d.FetchFile(ctx, src, "/tmp", sum, 128<<20)
		if err != nil {
			return fmt.Errorf("preparing Geyser: %w", err)
		}
		if err := os.Rename(tmp, jar); err != nil {
			return err
		}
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
