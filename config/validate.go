package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
)

var (
	propertyName  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	sysPropName   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]*$`)
	addonName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	playerName    = regexp.MustCompile(`^\.?[A-Za-z0-9_]+$`)
	uuidPattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	questionID    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	checksumRegex = regexp.MustCompile(`^(sha256:[a-f0-9]{64}|sha512:[a-f0-9]{128})$`)
	tzPattern     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)
)

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// Validate checks the invariants the runtime relies on. For a hand-written
// or chart-rendered configuration it is the only full check.
func Validate(cfg *runtimev1.Config) error {
	s := &cfg.Server
	return errors.Join(slices.Concat(
		validateWorldPolicy(s),
		validateSoftware(s.Software, cfg.Runtime),
		validateGame(s.Game),
		validateProperties(s),
		validateSystemProperties(s.JVM.SystemProperties),
		validatePlatform(s),
		validateNetwork(s),
		validateAddons(s),
		validateBedrockPacks(s),
		validateModpack(s),
		validateBootstrap(s.Bootstrap),
		validateQuestion(s.ConfirmQuestion),
	)...)
}

func validateWorldPolicy(s *runtimev1.ServerConfig) []error {
	switch s.WorldPolicy {
	case "", runtimev1.WorldPolicyAuto, runtimev1.WorldPolicyRequireExisting:
	case runtimev1.WorldPolicyRequireNew:
		if s.Bootstrap != nil && s.Bootstrap.Archive != nil {
			return []error{errors.New("server.worldPolicy RequireNew cannot import a bootstrap archive")}
		}
	default:
		return []error{fmt.Errorf("server.worldPolicy must be Auto, RequireExisting or RequireNew, got %q", s.WorldPolicy)}
	}
	return nil
}

func validateSoftware(sw runtimev1.Software, rt runtimev1.Runtime) []error {
	var errs []error
	switch sw.Type {
	case runtimev1.SoftwareLeaf, runtimev1.SoftwareQuilt, runtimev1.SoftwareVanilla, runtimev1.SoftwarePaper, runtimev1.SoftwarePurpur, runtimev1.SoftwareFolia,
		runtimev1.SoftwareFabric, runtimev1.SoftwareNeoForge, runtimev1.SoftwareForge, runtimev1.SoftwarePumpkin, runtimev1.SoftwareBedrock:
	case "":
		errs = append(errs, errors.New("server.software.type is empty"))
	default:
		errs = append(errs, fmt.Errorf("server.software.type %q is not supported by this runtime", sw.Type))
	}
	if sw.LoaderVersion != "" && (!sw.Type.ModLoader() || !runtimev1.ValidPin(sw.LoaderVersion)) {
		errs = append(errs, errors.New("server.software.loaderVersion needs an exact loader on Fabric, Quilt, Forge or NeoForge"))
	}
	if _, _, err := sw.Lwjgl3ify(); err != nil {
		errs = append(errs, fmt.Errorf("server.software: %w", err))
	}
	if sw.Build != "" && (!sw.Type.PaperLike() || !runtimev1.ValidPin(sw.Build)) {
		errs = append(errs, errors.New("server.software.build needs an exact build of Paper, Purpur, Folia or Leaf"))
	}
	if sw.BuildSHA256 != "" && (sw.Type != runtimev1.SoftwarePurpur || sw.Build == "" || !checksumRegex.MatchString("sha256:"+sw.BuildSHA256)) {
		errs = append(errs, errors.New("server.software.buildSHA256 needs a Purpur build and its 64 lowercase hex digits"))
	}
	if rt.Resolve && sw.Type == runtimev1.SoftwareBedrock {
		errs = append(errs, errors.New("Bedrock has no upstream resolution: use a bundled version"))
	}
	if rt.InstallSHA256 != "" && !completePin(sw.Type, rt) {
		errs = append(errs, errors.New("runtime.installSHA256 needs a complete, concrete runtime pin, with a data version on Java"))
	}
	return errs
}

// completePin reports whether rt names one exact installation of t.
func completePin(t runtimev1.SoftwareType, rt runtimev1.Runtime) bool {
	switch {
	case rt.Resolve, t == runtimev1.SoftwareBedrock:
		return false
	case !checksumRegex.MatchString("sha256:" + rt.InstallSHA256):
		return false
	case rt.DataVersion < 0, t.Native() != (rt.DataVersion == 0):
		return false
	case t.ModLoader() != (rt.LoaderVersion != ""):
		return false
	}
	return (t.PaperLike() || t.Native()) == (rt.Build != "")
}

func validateQuestion(q *runtimev1.QuestionConfirmation) []error {
	if q != nil && !questionID.MatchString(q.ID) {
		return []error{errors.New("server.confirmQuestion.id must be the 32 lowercase hex digits that the server reported")}
	}
	return nil
}

func validateGame(g runtimev1.Game) []error {
	var errs []error
	if g.MaxPlayers < 1 {
		errs = append(errs, fmt.Errorf("server.game.maxPlayers %d is not positive", g.MaxPlayers))
	}
	if hasControl(strings.ReplaceAll(g.MOTD, "\n", "")) || strings.Count(g.MOTD, "\n") > 1 {
		errs = append(errs, errors.New("server.game.motd must be at most two lines without control characters"))
	}
	return errs
}

func validateProperties(s *runtimev1.ServerConfig) []error {
	var errs []error
	for _, p := range s.Properties {
		if s.Software.Type == runtimev1.SoftwareBedrock && p.Name == "server-public-ip" && p.Value != "" && !publicIP(p.Value) {
			errs = append(errs, errors.New("server-public-ip requires an IPv4 or IPv6 address without a port"))
		}
		if !propertyName.MatchString(p.Name) || s.Software.Type == runtimev1.SoftwarePumpkin && !runtimev1.PumpkinPropertyName(p.Name) {
			errs = append(errs, fmt.Errorf("server property name %q is invalid", p.Name))
		}
		if hasControl(p.Value) {
			errs = append(errs, fmt.Errorf("server property %q contains control characters", p.Name))
		}
	}
	return errs
}

// publicIP accepts an IPv6 address with or without brackets.
func publicIP(s string) bool {
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") && strings.Contains(s, ":") {
		s = s[1 : len(s)-1]
	}
	addr, err := netip.ParseAddr(s)
	return err == nil && addr.Zone() == "" && !addr.IsUnspecified() && !addr.IsMulticast()
}

func validateSystemProperties(list []runtimev1.SystemProperty) []error {
	var errs []error
	for _, p := range list {
		if !sysPropName.MatchString(p.Name) {
			errs = append(errs, fmt.Errorf("system property name %q is invalid", p.Name))
		}
		if hasControl(p.Value) {
			errs = append(errs, fmt.Errorf("system property %q contains control characters", p.Name))
		}
	}
	return errs
}

// validatePlatform checks what only native or only Java servers support.
func validatePlatform(s *runtimev1.ServerConfig) []error {
	if s.Software.Type.Native() {
		return validateNative(s)
	}
	var errs []error
	if h := s.JVM.HeapPercentage; h < 25 || h > 90 {
		errs = append(errs, fmt.Errorf("server.jvm.heapPercentage %d is out of range", h))
	}
	switch s.JVM.GarbageCollector {
	case runtimev1.GarbageCollectorG1, runtimev1.GarbageCollectorZGC:
	default:
		errs = append(errs, fmt.Errorf("server.jvm.garbageCollector %q is unknown", s.JVM.GarbageCollector))
	}
	return errs
}

func validateNative(s *runtimev1.ServerConfig) []error {
	var errs []error
	if len(s.JVM.SystemProperties) > 0 || len(s.Addons) > 0 || len(s.Configs) > 0 {
		errs = append(errs, errors.New("native servers do not support Java properties, addons or managed plugin configs"))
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
		if nw.LevelType != "" || nw.GeneratorSettings != "" || nw.GenerateStructures != nil {
			errs = append(errs, errors.New("native servers only support a seed for new worlds"))
		}
	}
	return errs
}

// CheckProxyV2 says what to do about software that can't read a PROXY v2
// header, or returns nil.
func CheckProxyV2(sw runtimev1.Software) error {
	if sw.SupportsProxyV2() {
		return nil
	}
	got := fmt.Sprintf("%s %s", sw.Type, sw.Version)
	if sw.Build != "" {
		got += " build " + sw.Build
	}
	return fmt.Errorf("server.proxyProtocol V2 needs Paper from 1.18.2 build 360, Purpur from 1.18.2 build 1630, Leaf, Folia, or Pumpkin from 26.4, got %s: choose a newer version or build, or set proxyProtocol to None", got)
}

func validateNetwork(s *runtimev1.ServerConfig) []error {
	var errs []error
	if s.Bedrock && s.Software.Type != runtimev1.SoftwarePumpkin {
		errs = append(errs, fmt.Errorf("server.bedrock is Pumpkin's own listener, which %s does not have", s.Software.Type))
	}
	if !tzPattern.MatchString(s.TimeZone) {
		errs = append(errs, fmt.Errorf("server.timeZone %q is invalid", s.TimeZone))
	}
	switch s.ProxyProtocol {
	case runtimev1.ProxyProtocolNone:
	case runtimev1.ProxyProtocolV2:
		if err := CheckProxyV2(s.Software); err != nil {
			errs = append(errs, err)
		}
	default:
		errs = append(errs, fmt.Errorf("server.proxyProtocol %q is unknown", s.ProxyProtocol))
	}
	return errs
}

func validateAddons(s *runtimev1.ServerConfig) []error {
	var errs []error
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
	return errs
}

func validateBedrockPacks(s *runtimev1.ServerConfig) []error {
	if len(s.BedrockPacks) == 0 {
		return nil
	}
	var errs []error
	if s.Software.Type != runtimev1.SoftwareBedrock || len(s.BedrockPacks) > 16 {
		errs = append(errs, errors.New("server.bedrockPacks accepts at most 16 archives on Bedrock only"))
	}
	for i, p := range s.BedrockPacks {
		if !httpsURL(p.URL) || !checksumRegex.MatchString(p.Checksum) {
			errs = append(errs, fmt.Errorf("server.bedrockPacks[%d] needs an HTTPS URL without credentials and a SHA-256 or SHA-512 checksum", i))
		}
	}
	return errs
}

// httpsURL reports whether raw is an absolute HTTPS URL without credentials.
func httpsURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

func validateModpack(s *runtimev1.ServerConfig) []error {
	m := s.Modpack
	if m == nil {
		return nil
	}
	var errs []error
	if t := s.Software.Type; !t.ModLoader() {
		errs = append(errs, fmt.Errorf("server.modpack needs Fabric, Quilt, Forge or NeoForge, not %s", t))
	}
	switch m.Format {
	case "", "Modrinth":
		if m.File != "" {
			errs = append(errs, errors.New("server.modpack.file requires format ServerZip"))
		}
	case runtimev1.ModpackServerZip:
		if !runtimev1.ValidPin(s.Software.LoaderVersion) {
			errs = append(errs, errors.New("ServerZip needs an explicit server.software.loaderVersion"))
		}
		if m.File != "" && (m.URL != "" || !plainFilename(m.File)) {
			errs = append(errs, errors.New("server.modpack.file must be a single filename and cannot be combined with url"))
		}
	default:
		errs = append(errs, errors.New("server.modpack.format must be Modrinth or ServerZip"))
	}
	if m.File == "" && !httpsURL(m.URL) {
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
	return errs
}

func plainFilename(s string) bool {
	return s != "." && s != ".." && len(s) <= 255 && !strings.ContainsAny(s, "/\\:") && !hasControl(s)
}

func validateBootstrap(b *runtimev1.Bootstrap) []error {
	if b == nil {
		return nil
	}
	var errs []error
	if nw := b.NewWorld; nw != nil && (hasControl(nw.Seed) || hasControl(nw.LevelType) || hasControl(nw.GeneratorSettings)) {
		errs = append(errs, errors.New("server.bootstrap.newWorld contains control characters"))
	}
	if b.Archive != nil {
		if !strings.HasPrefix(b.Archive.URL, "https://") {
			errs = append(errs, errors.New("server.bootstrap.archive.url must be https"))
		}
		if !checksumRegex.MatchString(b.Archive.Checksum) {
			errs = append(errs, errors.New("server.bootstrap.archive.checksum is invalid"))
		}
	}
	if (b.NewWorld != nil) == (b.Archive != nil) {
		errs = append(errs, errors.New("server.bootstrap must set exactly one source"))
	}
	return errs
}

func validateBedrockAccess(b *runtimev1.BedrockAccess) []error {
	var errs []error
	check := func(list string, p runtimev1.BedrockPlayer, needsXUID bool) {
		if !runtimev1.ValidGamertag(p.Name) {
			errs = append(errs, fmt.Errorf("%s name %.64q is invalid", list, p.Name))
		}
		if (p.XUID != "" || needsXUID) && !runtimev1.ValidXUID(p.XUID) {
			errs = append(errs, fmt.Errorf("%s player %.64q has an invalid xuid", list, p.Name))
		}
	}
	for _, p := range b.Operators {
		check("bedrock.operators", p, true)
	}
	if b.Allowlist != nil {
		for _, p := range b.Allowlist.Players {
			check("bedrock.allowlist", p, false)
		}
	}
	return errs
}

func validateAccess(a *runtimev1.Access) error {
	var errs []error
	if b := a.Bedrock; b != nil {
		errs = append(errs, validateBedrockAccess(b)...)
	}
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
