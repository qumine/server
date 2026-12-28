package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/archive"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/world"
)

// ignoredInEmpty may be in an "empty" data directory: a fresh volume's
// lost+found and the agent's state.
var ignoredInEmpty = []string{"lost+found", datadir.StateDir}

var errNotEmpty = errors.New("the data directory is not empty")

// CheckEmpty permits lost+found and agent metadata on a fresh volume.
func CheckEmpty(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !slices.Contains(ignoredInEmpty, e.Name()) {
			return fmt.Errorf("%w (found %s)", errNotEmpty, e.Name())
		}
	}
	return nil
}

// ClearInterrupted clears the partial data a killed restore left behind.
// datadir.Restoring is written into the checked-empty data directory
// before extraction and removed once the world was inspected, so finding
// it means clearing is safe.
func ClearInterrupted(dataDir string, log *slog.Logger) error {
	if err := datadir.CheckStateDir(dataDir); err != nil {
		return err
	}
	fi, err := os.Lstat(filepath.Join(dataDir, datadir.Restoring))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("invalid restore marker %s", datadir.Restoring)
	}
	log.Warn("clearing the partial data of an interrupted restore")
	return clearDir(dataDir)
}

// clearDir removes everything but lost+found, after a failed restore. The
// state directory, which holds the sentinel, goes last and only after
// everything else is gone, so an interrupted clear is retried.
func clearDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if e.Name() == "lost+found" || e.Name() == datadir.StateDir {
			continue
		}
		errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(dir, datadir.StateDir))
}

func validateRestore(req agentv1.RestoreRequest) (fetch.Checksum, error) {
	if req.ResetDimension != "" && req.ResetDimension != "nether" && req.ResetDimension != "end" {
		return fetch.Checksum{}, errors.New("restore.resetDimension must be nether or end")
	}
	u, err := url.Parse(req.URL)
	if err != nil || u.Host == "" || u.Scheme != "https" {
		return fetch.Checksum{}, errors.New("restore.url must be an https URL")
	}
	sum, err := fetch.ParseChecksum(req.Checksum)
	if err != nil {
		return fetch.Checksum{}, fmt.Errorf("restore.checksum: %w", err)
	}
	if req.MaxBytes <= 0 {
		return fetch.Checksum{}, errors.New("restore.maxBytes must be positive")
	}
	return sum, nil
}

// Restore downloads an archive into the data volume (/tmp is small),
// verifies it before extracting anything into the empty volume, and
// inspects the restored world. MaxBytes caps the download and the
// extracted size. A failed restore leaves the volume empty again, and so
// does the next Restore after a killed one.
func Restore(ctx context.Context, d *datadir.Dir, req agentv1.RestoreRequest, dl *fetch.Downloader, log *slog.Logger) (agentv1.RestoreResult, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var res agentv1.RestoreResult
	sum, err := validateRestore(req)
	if err != nil {
		return res, err
	}
	dataDir := d.Path
	if err := ClearInterrupted(dataDir, log); err != nil {
		return res, err
	}
	if err := CheckEmpty(dataDir); err != nil {
		return res, err
	}
	tmpDir := datadir.TmpDir(dataDir)
	defer os.RemoveAll(tmpDir)

	log.Info("downloading archive", "url", fetch.Redact(req.URL))
	var path string
	err = fetch.Retry(ctx, 3, func() error {
		var err error
		path, _, err = dl.FetchFile(ctx, req.URL, tmpDir, sum, req.MaxBytes)
		return err
	})
	if err != nil {
		return res, err
	}
	f, err := os.Open(path)
	if err != nil {
		return res, err
	}
	defer f.Close()

	// Checked again under the lock the extraction holds, so nothing is
	// written between the check and the extraction.
	err = d.Update(func() error {
		if err := CheckEmpty(dataDir); err != nil {
			return err
		}
		info, err := extract(ctx, f, dataDir, req, log)
		if err != nil {
			if cerr := clearDir(dataDir); cerr != nil {
				log.Error("cleaning up after a failed restore", "err", cerr)
			}
			return err
		}
		res.World = info
		res.ResetDimension = req.ResetDimension
		return nil
	})
	return res, err
}

func extract(ctx context.Context, f *os.File, dataDir string, req agentv1.RestoreRequest, log *slog.Logger) (agentv1.WorldInfo, error) {
	sentinel := filepath.Join(dataDir, datadir.Restoring)
	if err := datadir.WriteFileAtomic(sentinel, nil, 0o644); err != nil {
		return agentv1.WorldInfo{}, err
	}
	// .qumine may be new: its entry must be on disk before extracted data.
	if err := datadir.SyncDir(dataDir); err != nil {
		return agentv1.WorldInfo{}, err
	}
	ex, err := archive.Extract(ctx, f, dataDir, archive.Options{MaxBytes: req.MaxBytes})
	if err != nil {
		return agentv1.WorldInfo{}, fmt.Errorf("extracting archive: %w", err)
	}
	log.Info("archive extracted", "format", ex.Format, "files", ex.Files, "bytes", ex.Bytes, "layout", ex.Layout)
	// Release the space occupied by the download before normalizing the world.
	f.Close()
	_ = os.Remove(f.Name())
	old, err := world.NormalizeLevelName(dataDir)
	if err != nil {
		return agentv1.WorldInfo{}, err
	}
	if old != "" {
		log.Info("moved world to the runtime's level name", "from", old, "to", datadir.LevelName)
	}
	info, err := world.Inspect(dataDir)
	if err != nil {
		return agentv1.WorldInfo{}, fmt.Errorf("inspecting restored world: %w", err)
	}
	if req.ResetDimension != "" {
		if info.SoftwareType == "" || info.SoftwareType == "Bedrock" || info.SoftwareType == "Pumpkin" {
			return agentv1.WorldInfo{}, errors.New("dimension resets require a Java world")
		}
		if err := resetTerrain(dataDir, req.ResetDimension); err != nil {
			return agentv1.WorldInfo{}, err
		}
	}
	if err := datadir.WriteFileAtomic(filepath.Join(dataDir, datadir.Restored), nil, 0o644); err != nil {
		return agentv1.WorldInfo{}, err
	}
	// After a crash, the sentinel must still be there unless the world is
	// complete on disk, and gone once a success was reported.
	if err := datadir.SyncFS(dataDir); err != nil {
		return agentv1.WorldInfo{}, err
	}
	if err := os.Remove(sentinel); err != nil {
		return agentv1.WorldInfo{}, err
	}
	return info, datadir.SyncDir(filepath.Dir(sentinel))
}

// resetTerrain runs under the restore lock on a fresh, verified extraction.
// Keep metadata, players, mod files and the other dimensions. Do not follow
// archive links, even when they point at another directory inside the world.
func resetTerrain(dataDir, dimension string) error {
	var layouts []string
	switch dimension {
	case "nether":
		layouts = []string{"world/DIM-1", "world_nether/DIM-1", "world/dimensions/minecraft/the_nether"}
	case "end":
		layouts = []string{"world/DIM1", "world_the_end/DIM1", "world/dimensions/minecraft/the_end"}
	default:
		return errors.New("unknown dimension")
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	var found string
	for _, layout := range layouts {
		dir := ""
		for part := range strings.SplitSeq(layout, "/") {
			dir = filepath.Join(dir, part)
			fi, err := root.Lstat(dir)
			if errors.Is(err, os.ErrNotExist) {
				dir = ""
				break
			}
			if err != nil {
				return err
			}
			if !fi.IsDir() {
				return fmt.Errorf("unsafe dimension directory %s", dir)
			}
		}
		if dir == "" {
			continue
		}
		if found != "" {
			return errors.New("multiple dimension layouts found, refusing terrain reset")
		}
		found = dir
	}
	if found == "" {
		return fmt.Errorf("could not locate saved %s terrain", dimension)
	}
	for _, part := range []string{"region", "entities", "poi"} {
		dir := filepath.Join(found, part)
		fi, err := root.Lstat(dir)
		if part != "region" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("unsafe terrain directory %s", dir)
		}
		if err := root.RemoveAll(dir); err != nil {
			return fmt.Errorf("resetting %s: %w", dir, err)
		}
	}
	return nil
}
