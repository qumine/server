// Package datadir is the data volume: its layout, the agent's handle on it
// and how it writes files there.
package datadir

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// StateDir holds the agent's own state. Backups include it, so a restored
// server keeps knowing which files the runtime installed.
const StateDir = ".qumine"

// SoftwareMarker records the software that last ran on the data directory,
// relative to it. The agent writes it at every start; detection, restart
// pins, downgrade checks and backup verification read it.
const SoftwareMarker = StateDir + "/software.json"

// MaxConfigBytes bounds both reads and writes of runtime-managed configuration.
const MaxConfigBytes = 4 << 20

// LevelName is the main world's directory, enforced as level-name.
const LevelName = "world"

// Tmp is scratch space in the data volume (/tmp is small), relative to it.
// Backups leave it out.
const Tmp = StateDir + "/tmp"

// Restoring marks a restore's extraction until the world was inspected,
// relative to the data directory. Extraction never touches it or Tmp.
const Restoring = StateDir + "/restoring"

// Host names the host that last ran a server on the volume, relative to the
// data directory. It is empty on a volume filled by a restore, and missing
// before v0.9.1 first starts on one. Every release leaves *.lock out of
// backups.
const Host = StateDir + "/host.lock"

var uploadTemp = regexp.MustCompile(`(?s)^\..*\.upload-[0-9a-f]{12}$`)

// IsUploadTemp reports whether base is the temporary file of a file API
// upload, which a killed agent leaves behind.
func IsUploadTemp(base string) bool { return uploadTemp.MatchString(base) }

// UploadTemp returns a new name IsUploadTemp matches for an upload to base,
// which it cuts to stay within the 255 bytes file systems allow.
func UploadTemp(base string) string {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	suffix := ".upload-" + hex.EncodeToString(rnd[:])
	base = base[:min(len(base), 255-len(".")-len(suffix))]
	return "." + strings.ToValidUTF8(base, "") + suffix
}

func TmpDir(dataDir string) string { return filepath.Join(dataDir, Tmp) }

// CheckStateDir requires real directories for agent state and scratch
// files before checking a restore marker or spooling an archive.
func CheckStateDir(dataDir string) error {
	for _, name := range []string{StateDir, Tmp} {
		fi, err := os.Lstat(filepath.Join(dataDir, name))
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil
		case err != nil:
			return err
		case fi.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("%s is a symbolic link: it must be a directory", name)
		case !fi.IsDir():
			return fmt.Errorf("%s is not a directory", name)
		}
	}
	return nil
}

// WriteFileAtomic writes through a temporary file and a rename, so readers
// never see a partial file, and returns once both are on disk.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	d, err := Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.WriteFile(filepath.Base(path), data, perm)
}

// SyncDir makes the creations, renames and removals in dir durable. A
// filesystem that cannot sync a directory (EINVAL, ENOTSUP) has nothing
// stronger to offer, so that counts as success.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return syncClose(d)
}

func syncClose(d *os.File) error {
	err := d.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		err = nil
	}
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// Exists reports whether path exists (without following a final symlink).
func Exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// FreeBytes bounds downloads and extraction by the volume's available space.
// If the filesystem cannot report it, keep a finite fallback of 1 TiB.
func FreeBytes(dir string) int64 {
	available, _, ok := filesystemBytes(dir)
	if !ok {
		return 1 << 40
	}
	return available
}

// Space reports bytes available to the agent and total filesystem capacity.
// Unlike FreeBytes, a missing measurement never yields a download budget.
func Space(dir string) (available, capacity int64, ok bool) {
	available, capacity, ok = filesystemBytes(dir)
	return available, capacity, ok && capacity > 0
}

func filesystemBytes(dir string) (available, capacity int64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil || st.Bsize <= 0 {
		return 0, 0, false
	}
	// A negative unprivileged balance can wrap in the unsigned field.
	if st.Bavail > st.Blocks {
		st.Bavail = 0
	}
	return availableBytes(st.Bavail, uint64(st.Bsize)), availableBytes(st.Blocks, uint64(st.Bsize)), true
}

func availableBytes(blocks, size uint64) int64 {
	if blocks > math.MaxInt64/size {
		return math.MaxInt64
	}
	return int64(blocks * size)
}
