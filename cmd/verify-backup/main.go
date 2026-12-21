// Command verify-backup rehearses a restore without starting a server.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/archive"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/world"
)

func main() {
	checksum := flag.String("checksum", "", "trusted sha256:hex or sha512:hex digest")
	limit := flag.Int64("max-bytes", 0, "maximum archive and extracted bytes (each)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: verify-backup -checksum DIGEST -max-bytes N ARCHIVE")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	result, err := verify(flag.Arg(0), *checksum, *limit)
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(result)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "verify-backup:", err)
		os.Exit(1)
	}
}

type report struct {
	World agentv1.WorldInfo   `json:"world"`
	Pins  *runtimev1.Software `json:"recordedPins,omitempty"`
}

func verify(path, checksum string, limit int64) (result report, err error) {
	sum, err := fetch.ParseChecksum(checksum)
	if err != nil {
		return result, err
	}
	if limit <= 0 {
		return result, errors.New("-max-bytes must be positive")
	}
	scratch, err := os.MkdirTemp("", "verify-backup-")
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()

	f, err := os.CreateTemp(scratch, "archive-")
	if err != nil {
		return result, err
	}
	defer f.Close()
	if err := copyVerified(f, path, sum, limit); err != nil {
		return result, err
	}
	dir := filepath.Join(scratch, "data")
	if err := os.Mkdir(dir, 0700); err != nil {
		return result, err
	}
	if _, err := archive.Extract(context.Background(), f, dir, archive.Options{MaxBytes: limit}); err != nil {
		return result, fmt.Errorf("extracting archive: %w", err)
	}
	if _, err := world.NormalizeLevelName(dir); err != nil {
		return result, err
	}
	info, err := world.Inspect(dir)
	if err != nil {
		return result, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return result, err
	}
	defer root.Close()
	if err := world.CheckFormat(root, runtimev1.SoftwareType(info.SoftwareType)); err != nil {
		return result, err
	}
	level := "world/level.dat"
	if info.SoftwareType == "Bedrock" {
		level = "worlds/world/level.dat"
	}
	fi, err := root.Lstat(level)
	if err != nil {
		return result, err
	}
	if !fi.Mode().IsRegular() || fi.Size() == 0 {
		return result, fmt.Errorf("expected a nonempty regular %s", level)
	}
	return report{World: info, Pins: recordedPins(root)}, nil
}

// Extract only this snapshot, even if the source changes between passes.
func copyVerified(dst *os.File, path string, sum fetch.Checksum, limit int64) error {
	src, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer src.Close()
	fi, err := src.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New("expected a regular archive file")
	}
	if fi.Size() > limit {
		return errors.New("archive exceeds -max-bytes")
	}
	h := sum.New()
	if _, err := io.CopyN(io.MultiWriter(dst, h), src, fi.Size()); err != nil {
		return err
	}
	if !sum.Matches(h.Sum(nil)) {
		return errors.New("archive checksum mismatch")
	}
	return nil
}

// The writable marker is a hint. Never pass through other fields or URLs.
func recordedPins(root *os.Root) *runtimev1.Software {
	data, err := datadir.ReadRegular(root, datadir.SoftwareMarker, 64<<10)
	var m runtimev1.Software
	if err != nil || json.Unmarshal(data, &m) != nil || !runtimev1.ValidPin(m.Version) {
		return nil
	}
	if !m.Type.Native() && !m.Type.PaperLike() && !m.Type.ModLoader() && m.Type != runtimev1.SoftwareVanilla {
		return nil
	}
	pins := runtimev1.Software{Type: m.Type, Version: m.Version}
	if m.Type.ModLoader() && runtimev1.ValidPin(m.LoaderVersion) {
		pins.LoaderVersion = m.LoaderVersion
	}
	if runtimev1.ValidPin(m.Build) {
		pins.Build = m.Build
	}
	return &pins
}
