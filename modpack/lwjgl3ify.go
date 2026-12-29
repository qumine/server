package modpack

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/dist"
	"github.com/qumine/server/zipguard"
)

// lwjgl3ifyClasses is in the names of its entries, which a JAR never compresses.
// So a JAR is only unpacked to scratch storage if it may be the mod, whatever
// its file is called.
var lwjgl3ifyClasses = []byte("me/eigenraven/lwjgl3ify/")

// A finder looks for want in what is written to it.
type finder struct {
	want, tail []byte
	found      bool
}

func (f *finder) Write(b []byte) (int, error) {
	if f.found {
		return len(b), nil
	}
	// A match may start in one write and end in the next.
	keep := len(f.want) - 1
	f.tail = append(f.tail, b[:min(len(b), keep)]...)
	f.found = bytes.Contains(f.tail, f.want) || bytes.Contains(b, f.want)
	last := f.tail
	if len(b) >= keep {
		last = b
	}
	f.tail = append(f.tail[:0], last[max(0, len(last)-keep):]...)
	return len(b), nil
}

// lwjgl3ifyVersion is the version of lwjgl3ify that the JAR says it is, or ""
// for another mod. It only tells which launcher the pack was made for: the
// launcher itself never comes from the pack.
func lwjgl3ifyVersion(ctx context.Context, jar *zip.File, buf []byte) (string, error) {
	f, err := os.CreateTemp("", "qumine-jar-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := readEntry(ctx, jar, f, buf); err != nil {
		return "", err
	}
	size := int64(jar.UncompressedSize64)
	if err := zipguard.CheckJar(f, size); err != nil {
		return "", fmt.Errorf("%s: %w", jar.Name, err)
	}
	z, err := zip.NewReader(f, size)
	if err != nil {
		return "", nil // Forge will say what is wrong with it.
	}
	var info *zip.File
	for _, e := range z.File {
		if e.Name != "mcmod.info" {
			continue
		}
		if info != nil {
			return "", fmt.Errorf("%s has more than one mcmod.info", jar.Name)
		}
		info = e
	}
	if info == nil {
		return "", nil
	}
	data, err := readMetadata(info)
	if err != nil {
		return "", fmt.Errorf("%s: %w", jar.Name, err)
	}
	// It is a list of mods, bare in the older format.
	type mod struct{ ModID, Version string }
	var file struct{ ModList []mod }
	if json.Unmarshal(data, &file.ModList) != nil && json.Unmarshal(data, &file) != nil {
		return "", nil
	}
	version := ""
	for _, m := range file.ModList {
		if m.ModID != "lwjgl3ify" {
			continue
		}
		if version != "" || m.Version == "" {
			return "", fmt.Errorf("%s does not name one version of lwjgl3ify", jar.Name)
		}
		version = m.Version
	}
	return version, nil
}

func readMetadata(f *zip.File) ([]byte, error) {
	const limit = 1 << 20
	r, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && len(data) > limit {
		err = errors.New("mcmod.info is larger than 1 MiB")
	}
	return data, err
}

// checkLauncher compares the lwjgl3ify in the pack with the loader version,
// which must name the same or none, too.
func (p *Plan) checkLauncher(have string) error {
	if p.sw.Type != runtimev1.SoftwareForge {
		return nil
	}
	incompatible := func(err error) error { return &Error{Reason: agentv1.ReasonModpackIncompatible, Err: err} }
	sw := runtimev1.Software{Type: p.sw.Type, Version: p.sw.Version, LoaderVersion: p.sw.LoaderVersion}
	forge, want, err := sw.Lwjgl3ify()
	if err != nil {
		return incompatible(err)
	}
	if have == want {
		return nil
	}
	if have != "" {
		sw.LoaderVersion = runtimev1.WithLwjgl3ify(forge, have)
		// Don't suggest a loader version that would be refused next.
		if err := dist.CheckLoader(sw); err != nil {
			return incompatible(err)
		}
	} else {
		sw.LoaderVersion = forge
	}
	if p.sw.ResolveLoader {
		p.LoaderVersion, p.sw.LoaderVersion = sw.LoaderVersion, sw.LoaderVersion
		p.identity = p.zipIdentity()
		return nil
	}
	if have == "" {
		return incompatible(fmt.Errorf("the pack does not need lwjgl3ify, set the loader version to %s", forge))
	}
	return incompatible(fmt.Errorf("the pack needs lwjgl3ify %s and its launcher, set the loader version to %s", have, sw.LoaderVersion))
}
