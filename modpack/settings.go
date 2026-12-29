package modpack

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"regexp"
	"strings"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/modpack/mrpack"
	"github.com/qumine/server/props"
)

const (
	settingsFile     = "server.properties"
	maxSettingsBytes = 1 << 20
)

// Settings are what a server ZIP's server.properties asks for in a new world.
// Nothing else in that file is used.
type Settings struct {
	// LevelType is a world type, such as rwg2_continents or minecraft:normal.
	LevelType   string `json:"levelType,omitempty"`
	AllowFlight *bool  `json:"allowFlight,omitempty"`
	// Problem says what is wrong with the file. It only matters to a new
	// world, so an installed pack keeps running with the one it has.
	Problem string `json:"problem,omitempty"`
}

// Check returns the problem as the error a new world fails with.
func (s *Settings) Check() error {
	if s == nil || s.Problem == "" {
		return nil
	}
	return modpackError(agentv1.ReasonModpackInvalid, settingsFile, "%s", s.Problem)
}

// A world type's name. The mod that brings it decides whether it exists.
var levelType = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}(?::[A-Za-z0-9_./-]{1,64})?$`)

// WorldSettings returns what the pack asks for in a new world, nil for a pack
// that isn't a server ZIP. A pack that an earlier release installed is opened
// once more for it. Its installed files and overrides stay as they are.
func (s *Syncer) WorldSettings(ctx context.Context, spec *runtimev1.Modpack, p *Plan) (*Settings, error) {
	if spec == nil || p == nil || spec.Format != runtimev1.ModpackServerZip {
		return nil, nil
	}
	if p.Settings == nil {
		var err error
		if p.Settings, err = s.readAgain(ctx, spec, p); err != nil {
			return nil, err
		}
	}
	if !p.cached {
		return p.Settings, nil // Apply saves them.
	}
	var st state
	if err := s.Dir.LoadState(stateFile, &st); err != nil {
		return nil, err
	}
	if st.Settings == nil && st.Pack == p.identity {
		st.Settings = p.Settings
		if err := s.Dir.Update(func() error { return s.Dir.SaveState(stateFile, &st) }); err != nil {
			return nil, err
		}
	}
	return p.Settings, nil
}

func (s *Syncer) readAgain(ctx context.Context, spec *runtimev1.Modpack, p *Plan) (*Settings, error) {
	name, err := s.fetchArchive(ctx, spec, p.sum)
	if err != nil {
		return nil, downloadError(err, "")
	}
	defer os.Remove(name)
	q := &Plan{exclude: p.exclude, Settings: new(Settings)}
	defer q.Close()
	if q.archive, err = os.Open(name); err != nil {
		return nil, err
	}
	fi, err := q.archive.Stat()
	if err != nil {
		return nil, err
	}
	files, root, err := q.serverEntries(ctx, q.archive, fi.Size())
	if err != nil {
		return nil, &Error{Reason: agentv1.ReasonModpackInvalid, Err: err}
	}
	found := false
	for _, f := range files {
		if strings.TrimPrefix(f.Name, root) != settingsFile || mrpack.Excluded(settingsFile, p.exclude) {
			continue
		}
		if err := q.readSettings(ctx, f, found, make([]byte, 32<<10)); err != nil {
			return nil, &Error{Reason: agentv1.ReasonModpackInvalid, Err: err}
		}
		found = true
	}
	return q.Settings, nil
}

// readSettings fails only if the archive can't be read.
func (p *Plan) readSettings(ctx context.Context, f *zip.File, again bool, buf []byte) error {
	switch {
	case again:
		p.Settings = &Settings{Problem: "the pack has more than one"}
		return nil
	case f.UncompressedSize64 > maxSettingsBytes:
		p.Settings = &Settings{Problem: "larger than 1 MiB"}
		return nil
	}
	var data bytes.Buffer
	if err := readEntry(ctx, f, &data, buf); err != nil {
		return err
	}
	s := new(Settings)
	if err := s.parse(data.Bytes()); err != nil {
		s = &Settings{Problem: err.Error()}
	}
	p.Settings = s
	return nil
}

func (s *Settings) parse(data []byte) error {
	file := props.Parse(data)
	value := func(key string) (string, error) {
		if file.Repeated(key) {
			return "", errors.New(key + " is set more than once")
		}
		v, _ := file.Get(key)
		return strings.TrimSpace(v), nil
	}
	v, err := value("level-type")
	if err != nil {
		return err
	}
	if v != "" && !levelType.MatchString(v) {
		return errors.New("level-type is not the name of a world type")
	}
	s.LevelType = v
	if v, err = value("allow-flight"); err != nil {
		return err
	}
	switch strings.ToLower(v) {
	case "":
	case "true":
		s.AllowFlight = new(true)
	case "false":
		s.AllowFlight = new(false)
	default:
		return errors.New("allow-flight must be true or false")
	}
	return nil
}
