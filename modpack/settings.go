package modpack

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"

	agentv1 "github.com/qumine/server/api/agent/v1"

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
	if *s != (Settings{}) {
		p.Settings = s
	}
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
