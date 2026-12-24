// Package pumpkintoml reads and writes pumpkin.toml, Pumpkin's configuration.
// Pumpkin rewrites the file at every start without comments, so a write keeps
// the values and not their layout.
package pumpkintoml

import (
	"errors"
	"fmt"
	"os"

	"github.com/pelletier/go-toml/v2"

	"github.com/qumine/server/datadir"
)

// File is relative to the data directory.
const File = "pumpkin.toml"

// Load returns the settings, empty without a file.
func Load(d *datadir.Dir) (map[string]any, error) {
	cfg := map[string]any{}
	data, err := datadir.ReadRegular(d.Root(), File, datadir.MaxConfigBytes)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", File, err)
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", File, err)
	}
	return cfg, nil
}

// Save replaces the file. The caller holds d's write lock (datadir.Update).
func Save(d *datadir.Dir, cfg map[string]any) error {
	data, err := toml.Marshal(cfg)
	if err != nil {
		return err
	}
	if len(data) > datadir.MaxConfigBytes {
		return fmt.Errorf("rendered %s is larger than %d MiB", File, datadir.MaxConfigBytes>>20)
	}
	return d.WriteFile(File, data, 0o644)
}
