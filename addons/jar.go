package addons

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"strings"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/zipguard"
)

// Files in a mod jar that name the loaders it was built for.
const (
	fabricModJSON    = "fabric.mod.json"
	quiltModJSON     = "quilt.mod.json"
	neoForgeModsTOML = "META-INF/neoforge.mods.toml"
	forgeModsTOML    = "META-INF/mods.toml"
	jarManifest      = "META-INF/MANIFEST.MF"
)

// checkMod refuses a mod, at name relative to the data directory, that the
// server's loader cannot load: not a jar, built only for another loader,
// or a Fabric mod that excludes the selected loader or Minecraft version.
// Multi-loader and library jars pass; the loader checks other dependencies.
func (s *Syncer) checkMod(w want, name string, scan *FabricScan) error {
	if w.addon.Kind != runtimev1.AddonMod {
		return nil
	}
	refuse := func(err error) error {
		return &Error{Reason: agentv1.ReasonAddonIncompatible, Addon: w.addon.Name, Err: err}
	}
	jar, size, err := datadir.OpenRegular(s.Dir.Root(), name)
	if err != nil {
		return refuse(fmt.Errorf("reading mod: %w", err))
	}
	defer jar.Close()
	if err := zipguard.CheckJar(jar, size); err != nil {
		return refuse(err)
	}
	zr, err := zip.NewReader(jar, size)
	if errors.Is(err, zip.ErrInsecurePath) {
		err = nil // only names; nothing is extracted
	}
	if err != nil {
		return refuse(fmt.Errorf("%s is not a jar (%w); mods are jar files for %s", fetch.Redact(w.addon.URL), err, s.Software))
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		switch f.Name {
		case fabricModJSON, quiltModJSON, neoForgeModsTOML, forgeModsTOML, jarManifest:
			files[f.Name] = f
		}
	}
	if s.Software == runtimev1.SoftwareFabric {
		if scan != nil && (files[fabricModJSON] == nil || !scan.record(w.path, files[fabricModJSON])) {
			scan.Unchecked = append(scan.Unchecked, w.path)
		}
		if err := s.checkFabric(files[fabricModJSON]); err != nil {
			return refuse(err)
		}
	}
	if err := checkLoader(s.Software, files); err != nil {
		return refuse(err)
	}
	return nil
}

// checkLoader compares the loaders a jar's metadata files name with the
// server's.
func checkLoader(server runtimev1.SoftwareType, files map[string]*zip.File) error {
	fabric, quilt := files[fabricModJSON] != nil, files[quiltModJSON] != nil
	neoForge, forge := files[neoForgeModsTOML] != nil, files[forgeModsTOML] != nil
	forFabric, forForge := fabric || quilt, neoForge || forge
	switch server {
	case runtimev1.SoftwareQuilt:
		if forForge && !forFabric {
			return errors.New("this mod requires Forge or NeoForge, but the server runs Quilt")
		}
	case runtimev1.SoftwareFabric:
		if quilt && !fabric && !forForge {
			return errors.New("this mod requires Quilt, but the server runs Fabric")
		}
		if forForge && !forFabric {
			found := neoForgeModsTOML
			if !neoForge {
				found = forgeModsTOML
			}
			return fmt.Errorf("this is a NeoForge or Forge mod (it has %s and no %s), but the server runs Fabric; use the mod's Fabric version", found, fabricModJSON)
		}
	case runtimev1.SoftwareForge:
		if neoForge && !forge {
			return errors.New("this mod requires NeoForge, but the server runs Forge")
		}
		if forFabric && !forForge && !fmlModType(files[jarManifest]) {
			return errors.New("this mod requires Fabric, but the server runs Forge")
		}
	case runtimev1.SoftwareNeoForge:
		if forFabric && !forForge && !fmlModType(files[jarManifest]) {
			return fmt.Errorf("this is a Fabric mod (it has %s and no %s), but the server runs NeoForge; use the mod's NeoForge version", fabricModJSON, neoForgeModsTOML)
		}
	}
	return nil
}

// fmlModType reports whether a jar manifest declares FMLModType, which
// marks a NeoForge library.
func fmlModType(f *zip.File) bool {
	if f == nil {
		return false
	}
	r, err := f.Open()
	if err != nil {
		return false
	}
	defer r.Close()
	data, _ := io.ReadAll(io.LimitReader(r, 64<<10))
	for line := range strings.Lines(string(data)) {
		if name, _, ok := strings.Cut(line, ":"); ok && strings.EqualFold(name, "FMLModType") {
			return true
		}
	}
	return false
}
