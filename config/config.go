// Package config loads the files the operator mounts (api/runtime/v1) and
// the metadata of the prepared game.
package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

type Paths struct {
	Config      string
	Access      string
	Data        string
	AgentToken  string
	JobRequest  string
	Termination string
	RuntimeInfo string
}

// Environment variables beyond the contract, for tests.
const (
	envJobRequest     = "QUMINE_JOB_REQUEST"
	envTerminationLog = "QUMINE_TERMINATION_LOG"
	envRuntimeInfo    = "QUMINE_RUNTIME_INFO"

	defaultTerminationLog = "/dev/termination-log"
	defaultRuntimeInfo    = "/opt/qumine/runtime.json"
)

func PathsFromEnv() Paths {
	return Paths{
		Config:      cmp.Or(os.Getenv(runtimev1.EnvConfig), runtimev1.ConfigPath),
		Access:      cmp.Or(os.Getenv(runtimev1.EnvAccess), runtimev1.AccessPath),
		Data:        cmp.Or(os.Getenv(runtimev1.EnvData), runtimev1.DataPath),
		AgentToken:  cmp.Or(os.Getenv(runtimev1.EnvAgentTokenFile), runtimev1.AgentTokenPath),
		JobRequest:  cmp.Or(os.Getenv(envJobRequest), runtimev1.JobDir+"/request.json"),
		Termination: cmp.Or(os.Getenv(envTerminationLog), defaultTerminationLog),
		RuntimeInfo: cmp.Or(os.Getenv(envRuntimeInfo), defaultRuntimeInfo),
	}
}

// RuntimeInfo describes a prepared installation and its launch files.
type RuntimeInfo struct {
	Type        runtimev1.SoftwareType `json:"type"`
	Version     string                 `json:"version"`
	Build       string                 `json:"build,omitempty"` // of a distribution that is not a mod loader
	JavaMajor   int                    `json:"javaMajor"`
	DataVersion int32                  `json:"dataVersion"`
	ServerJar   string                 `json:"serverJar,omitempty"`
	Log4jConfig string                 `json:"log4jConfig,omitempty"`
	// BundlerRepoDir holds the server jar's extracted libraries.
	BundlerRepoDir string `json:"bundlerRepoDir,omitempty"`
	// LoaderVersion is the mod loader version of a Fabric, Quilt, Forge or NeoForge
	// installation, such as "0.16.10" or "21.1.77".
	LoaderVersion string `json:"loaderVersion,omitempty"`
	// ArgFile is an absolute Java @argfile that starts a mod loader. When
	// set, the server starts with "@<ArgFile> nogui" instead of
	// "-jar <ServerJar> nogui".
	ArgFile string `json:"argFile,omitempty"`
}

func LoadRuntimeInfo(path string) (*RuntimeInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading runtime info: %w", err)
	}
	var ri RuntimeInfo
	if err := json.Unmarshal(data, &ri); err != nil {
		return nil, fmt.Errorf("parsing runtime info %s: %w", path, err)
	}
	if !ri.Type.Native() && ri.ServerJar == "" {
		return nil, fmt.Errorf("runtime info %s names no server jar", path)
	}
	return &ri, nil
}

// LoadConfig reads and validates the configuration. Unknown fields, such
// as the operator's pod settings, are ignored.
func LoadConfig(path string) (*runtimev1.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	var cfg runtimev1.Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config %s: %w", path, err)
	}
	// An explicit server-public-ip property takes precedence over a
	// load balancer address discovered by the operator.
	if ip := os.Getenv(runtimev1.EnvBedrockPublicIP); ip != "" && cfg.Server.Software.Type == runtimev1.SoftwareBedrock {
		props := cfg.Server.Properties
		i := slices.IndexFunc(props, func(p runtimev1.Property) bool { return p.Name == "server-public-ip" })
		if i < 0 {
			cfg.Server.Properties = append(cfg.Server.Properties, runtimev1.Property{Name: "server-public-ip", Value: ip})
		} else if props[i].Value == "" {
			props[i].Value = ip
		}
	}
	if err := Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// LoadAccess reads the access file. A missing file means no entries.
func LoadAccess(path string) (*runtimev1.Access, []byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &runtimev1.Access{}, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading access: %w", err)
	}
	a, err := ParseAccess(data)
	return a, data, err
}

func ParseAccess(data []byte) (*runtimev1.Access, error) {
	var a runtimev1.Access
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &a); err != nil {
			return nil, fmt.Errorf("parsing access: %w", err)
		}
	}
	if err := validateAccess(&a); err != nil {
		return nil, err
	}
	return &a, nil
}

var (
	propertyName  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)
	sysPropName   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]*$`)
	addonName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	playerName    = regexp.MustCompile(`^\.?[A-Za-z0-9_]+$`)
	uuidPattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	checksumRegex = regexp.MustCompile(`^(sha256:[a-f0-9]{64}|sha512:[a-f0-9]{128})$`)
	tzPattern     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)
)

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// Validate checks the invariants the runtime relies on, which the
// API already enforces, against a mismatched operator.
func Validate(cfg *runtimev1.Config) error {
	s := &cfg.Server
	var errs []error
	switch s.WorldPolicy {
	case "", runtimev1.WorldPolicyAuto, runtimev1.WorldPolicyRequireExisting:
	case runtimev1.WorldPolicyRequireNew:
		if s.Bootstrap != nil && s.Bootstrap.Archive != nil {
			errs = append(errs, errors.New("server.worldPolicy RequireNew cannot import a bootstrap archive"))
		}
	default:
		errs = append(errs, fmt.Errorf("server.worldPolicy must be Auto, RequireExisting or RequireNew, got %q", s.WorldPolicy))
	}
	switch s.Software.Type {
	case runtimev1.SoftwareLeaf, runtimev1.SoftwareQuilt, runtimev1.SoftwareVanilla, runtimev1.SoftwarePaper, runtimev1.SoftwarePurpur, runtimev1.SoftwareFolia,
		runtimev1.SoftwareFabric, runtimev1.SoftwareNeoForge, runtimev1.SoftwareForge, runtimev1.SoftwarePumpkin, runtimev1.SoftwareBedrock:
	case "":
		errs = append(errs, errors.New("server.software.type is empty"))
	default:
		errs = append(errs, fmt.Errorf("server.software.type %q is not supported by this runtime", s.Software.Type))
	}
	sw := s.Software
	if sw.LoaderVersion != "" && (!sw.Type.ModLoader() || !runtimev1.ValidPin(sw.LoaderVersion)) {
		errs = append(errs, errors.New("server.software.loaderVersion needs an exact loader on Fabric, Quilt, Forge or NeoForge"))
	}
	if sw.Build != "" && (!sw.Type.PaperLike() || !runtimev1.ValidPin(sw.Build)) {
		errs = append(errs, errors.New("server.software.build needs an exact build of Paper, Purpur, Folia or Leaf"))
	}
	if sw.BuildSHA256 != "" && (sw.Type != runtimev1.SoftwarePurpur || sw.Build == "" || !checksumRegex.MatchString("sha256:"+sw.BuildSHA256)) {
		errs = append(errs, errors.New("server.software.buildSHA256 needs a Purpur build and its 64 lowercase hex digits"))
	}
	if cfg.Runtime.Resolve && sw.Type == runtimev1.SoftwareBedrock {
		errs = append(errs, errors.New("Bedrock has no upstream resolution: use a bundled version"))
	}
	if sum := cfg.Runtime.InstallSHA256; sum != "" && (cfg.Runtime.Resolve || sw.Type == runtimev1.SoftwareBedrock || !checksumRegex.MatchString("sha256:"+sum) || sw.Type.Native() != (cfg.Runtime.DataVersion == 0) || cfg.Runtime.DataVersion < 0 || sw.Type.ModLoader() != (cfg.Runtime.LoaderVersion != "") || (sw.Type.PaperLike() || sw.Type.Native()) != (cfg.Runtime.Build != "")) {
		errs = append(errs, errors.New("runtime.installSHA256 needs a complete, concrete runtime pin, with a data version on Java"))
	}
	if s.Game.MaxPlayers < 1 {
		errs = append(errs, fmt.Errorf("server.game.maxPlayers %d is not positive", s.Game.MaxPlayers))
	}
	if hasControl(strings.ReplaceAll(s.Game.MOTD, "\n", "")) || strings.Count(s.Game.MOTD, "\n") > 1 {
		errs = append(errs, errors.New("server.game.motd must be at most two lines without control characters"))
	}
	for _, p := range s.Properties {
		if s.Software.Type == runtimev1.SoftwareBedrock && p.Name == "server-public-ip" && p.Value != "" {
			raw := p.Value
			if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") && strings.Contains(raw, ":") {
				raw = raw[1 : len(raw)-1]
			}
			if addr, err := netip.ParseAddr(raw); err != nil || addr.Zone() != "" || addr.IsUnspecified() || addr.IsMulticast() {
				errs = append(errs, errors.New("server-public-ip requires an IPv4 or IPv6 address without a port"))
			}
		}
		if !propertyName.MatchString(p.Name) {
			errs = append(errs, fmt.Errorf("server property name %q is invalid", p.Name))
		}
		if hasControl(p.Value) {
			errs = append(errs, fmt.Errorf("server property %q contains control characters", p.Name))
		}
	}
	for _, p := range s.JVM.SystemProperties {
		if !sysPropName.MatchString(p.Name) {
			errs = append(errs, fmt.Errorf("system property name %q is invalid", p.Name))
		}
		if hasControl(p.Value) {
			errs = append(errs, fmt.Errorf("system property %q contains control characters", p.Name))
		}
	}
	if s.Software.Type.Native() {
		if len(s.JVM.SystemProperties) > 0 || len(s.Addons) > 0 || len(s.Configs) > 0 {
			errs = append(errs, errors.New("native servers do not support Java properties, addons or managed plugin configs"))
		}
		if s.Software.Type == runtimev1.SoftwarePumpkin && len(s.Properties) > 0 {
			errs = append(errs, errors.New("Pumpkin uses pumpkin.toml instead of server.properties"))
		}
		if v := s.Game.GameMode; v != nil && hasControl(*v) {
			errs = append(errs, errors.New("invalid game mode"))
		}
		if v := s.Game.Difficulty; v != nil && hasControl(*v) {
			errs = append(errs, errors.New("invalid difficulty"))
		}
		if s.Software.Type == runtimev1.SoftwareBedrock {
			if s.Game.Hardcore != nil && *s.Game.Hardcore {
				errs = append(errs, errors.New("Bedrock Dedicated Server cannot create hardcore worlds"))
			}
			if s.Game.GameMode != nil && *s.Game.GameMode == "Spectator" {
				errs = append(errs, errors.New("Bedrock requires Survival, Creative or Adventure as the default game mode"))
			}
		}
		if s.Bootstrap != nil && s.Bootstrap.NewWorld != nil {
			nw := s.Bootstrap.NewWorld
			if hasControl(nw.Seed) {
				errs = append(errs, errors.New("world seed contains control characters"))
			}
			if nw.LevelType != "" || nw.GeneratorSettings != "" || nw.GenerateStructures != nil {
				errs = append(errs, errors.New("native servers only support a seed for new worlds"))
			}
		}
	} else {
		if h := s.JVM.HeapPercentage; h < 25 || h > 90 {
			errs = append(errs, fmt.Errorf("server.jvm.heapPercentage %d is out of range", h))
		}
		switch s.JVM.GarbageCollector {
		case runtimev1.GarbageCollectorG1, runtimev1.GarbageCollectorZGC:
		default:
			errs = append(errs, fmt.Errorf("server.jvm.garbageCollector %q is unknown", s.JVM.GarbageCollector))
		}
	}
	if !tzPattern.MatchString(s.TimeZone) {
		errs = append(errs, fmt.Errorf("server.timeZone %q is invalid", s.TimeZone))
	}
	switch s.ProxyProtocol {
	case runtimev1.ProxyProtocolNone, runtimev1.ProxyProtocolV2:
	default:
		errs = append(errs, fmt.Errorf("server.proxyProtocol %q is unknown", s.ProxyProtocol))
	}
	if s.ProxyProtocol == runtimev1.ProxyProtocolV2 && !s.Software.SupportsProxyV2() {
		errs = append(errs, fmt.Errorf("server.proxyProtocol V2 needs Paper, Purpur, Leaf or Folia with PROXY support, got %s %s", s.Software.Type, s.Software.Version))
	}
	if len(s.Addons) > 128 {
		errs = append(errs, errors.New("server.addons allows at most 128 entries"))
	}
	seen := map[string]bool{}
	for _, a := range s.Addons {
		if !addonName.MatchString(a.Name) || len(a.Name) > 64 {
			errs = append(errs, fmt.Errorf("addon name %q is invalid", a.Name))
		}
		key := string(a.Kind) + "/" + strings.ToLower(a.Name)
		if seen[key] {
			errs = append(errs, fmt.Errorf("addon %s %q is listed twice", a.Kind, a.Name))
		}
		seen[key] = true
		if !checksumRegex.MatchString(a.Checksum) {
			errs = append(errs, fmt.Errorf("addon %q has an invalid checksum", a.Name))
		}
		if !strings.HasPrefix(a.URL, "https://") {
			errs = append(errs, fmt.Errorf("addon %q: url must be https", a.Name))
		}
		switch a.Kind {
		case runtimev1.AddonDatapack:
		case runtimev1.AddonPlugin:
			if !s.Software.Type.PaperLike() {
				errs = append(errs, fmt.Errorf("addon %q: plugins need Paper, Purpur, Leaf or Folia", a.Name))
			}
		case runtimev1.AddonMod:
			if !s.Software.Type.ModLoader() {
				errs = append(errs, fmt.Errorf("addon %q: mods need Fabric, Quilt, Forge or NeoForge", a.Name))
			}
		default:
			errs = append(errs, fmt.Errorf("addon %q has unknown kind %q", a.Name, a.Kind))
		}
	}
	if len(s.BedrockPacks) > 0 {
		if s.Software.Type != runtimev1.SoftwareBedrock || len(s.BedrockPacks) > 16 {
			errs = append(errs, errors.New("server.bedrockPacks accepts at most 16 archives on Bedrock only"))
		}
		for i, p := range s.BedrockPacks {
			if u, err := url.Parse(p.URL); err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || !checksumRegex.MatchString(p.Checksum) {
				errs = append(errs, fmt.Errorf("server.bedrockPacks[%d] needs an HTTPS URL without credentials and a SHA-256 or SHA-512 checksum", i))
			}
		}
	}
	if m := s.Modpack; m != nil {
		if t := s.Software.Type; !t.ModLoader() {
			errs = append(errs, fmt.Errorf("server.modpack needs Fabric, Quilt, Forge or NeoForge, not %s", t))
		}
		switch m.Format {
		case "", "Modrinth":
			if m.File != "" {
				errs = append(errs, errors.New("server.modpack.file requires format ServerZip"))
			}
		case runtimev1.ModpackServerZip:
			if !runtimev1.ValidPin(sw.LoaderVersion) {
				errs = append(errs, errors.New("ServerZip needs an explicit server.software.loaderVersion"))
			}
			if m.File != "" && (m.URL != "" || len(m.File) > 255 || strings.ContainsAny(m.File, "/\\:") || hasControl(m.File) || m.File == "." || m.File == "..") {
				errs = append(errs, errors.New("server.modpack.file must be a single filename and cannot be combined with url"))
			}
		default:
			errs = append(errs, errors.New("server.modpack.format must be Modrinth or ServerZip"))
		}
		if u, err := url.Parse(m.URL); m.File == "" && (err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil) {
			errs = append(errs, errors.New("server.modpack.url must be https"))
		}
		if len(m.Exclude) > 64 {
			errs = append(errs, errors.New("server.modpack.exclude allows at most 64 patterns"))
		}
		for _, x := range m.Exclude {
			if _, err := path.Match(x, ""); err != nil || x == "" || len(x) > 128 || hasControl(x) || strings.HasPrefix(x, "/") || strings.Contains(x, "\\") {
				errs = append(errs, fmt.Errorf("invalid server.modpack.exclude pattern %q", x))
			}
		}
		if !checksumRegex.MatchString(m.Checksum) {
			errs = append(errs, errors.New("server.modpack.checksum is invalid"))
		}
	}
	if b := s.Bootstrap; b != nil {
		n := 0
		if b.NewWorld != nil {
			n++
			nw := b.NewWorld
			if hasControl(nw.Seed) || hasControl(nw.LevelType) || hasControl(nw.GeneratorSettings) {
				errs = append(errs, errors.New("server.bootstrap.newWorld contains control characters"))
			}
		}
		if b.Archive != nil {
			n++
			if !strings.HasPrefix(b.Archive.URL, "https://") {
				errs = append(errs, errors.New("server.bootstrap.archive.url must be https"))
			}
			if !checksumRegex.MatchString(b.Archive.Checksum) {
				errs = append(errs, errors.New("server.bootstrap.archive.checksum is invalid"))
			}
		}
		if n != 1 {
			errs = append(errs, errors.New("server.bootstrap must set exactly one source"))
		}
	}
	return errors.Join(errs...)
}

func validateAccess(a *runtimev1.Access) error {
	var errs []error
	for _, op := range a.Operators {
		if !uuidPattern.MatchString(op.UUID) {
			errs = append(errs, fmt.Errorf("operator %q has an invalid uuid", op.Name))
		}
		if !playerName.MatchString(op.Name) || len(op.Name) > 16 {
			errs = append(errs, fmt.Errorf("operator name %q is invalid", op.Name))
		}
		if op.Level < 1 || op.Level > 4 {
			errs = append(errs, fmt.Errorf("operator %q has invalid level %d", op.Name, op.Level))
		}
	}
	if al := a.Allowlist; al != nil {
		for _, p := range al.Players {
			if !playerName.MatchString(p.Name) || len(p.Name) > 16 {
				errs = append(errs, fmt.Errorf("allowlist name %q is invalid", p.Name))
			}
			if p.UUID != "" && !uuidPattern.MatchString(p.UUID) {
				errs = append(errs, fmt.Errorf("allowlist player %q has an invalid uuid", p.Name))
			}
		}
	}
	return errors.Join(errs...)
}
