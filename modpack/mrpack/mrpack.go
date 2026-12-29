// Package mrpack reads and validates Modrinth modpack files (.mrpack): a
// zip with modrinth.index.json at its root, the files it lists for
// download, and overrides/ and server-overrides/ trees copied over them.
// It does no I/O beyond the io.ReaderAt it is given, so the runtime and
// hosting validate a pack the same way.
package mrpack

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/zipguard"
)

// Limits. The volume's free space is the runtime's real ceiling.
const (
	// IndexName is the index's name at the root of the zip.
	IndexName     = "modrinth.index.json"
	MaxIndexBytes = 8 << 20
	MaxFiles      = 5000
	MaxFileBytes  = 1 << 30
	// SizeSlack is how much larger than its fileSize a file may be. The
	// format gives sizes for progress bars, and packs get them wrong by a few
	// bytes: the SHA-512 decides what is installed.
	SizeSlack = 64 << 10
	// MaxOverrides caps the zip entries under the override roots.
	MaxOverrides = 100_000
	// MaxDownloads caps the download URLs of one file.
	MaxDownloads    = 8
	MaxURLLength    = 2048
	MaxPathBytes    = 512
	MaxPathSegments = 32
)

// Hosts are the ones that packs on Modrinth may download from.
// https://support.modrinth.com/en/articles/8802351-modrinth-modpack-format-mrpack
var Hosts = []string{"cdn.modrinth.com", "github.com", "raw.githubusercontent.com", "gitlab.com"}

// The override roots, in the order they apply: the later one wins.
const (
	OverridesDir       = "overrides/"
	ServerOverridesDir = "server-overrides/"
)

// ErrInvalid wraps every error of Open and CheckPath: the pack is refused
// as a whole.
var ErrInvalid = errors.New("invalid modpack")

// ErrIncompatible wraps the errors of Loader: the pack needs a loader the
// runtime does not run.
var ErrIncompatible = errors.New("incompatible modpack")

// Env is whether a dedicated server needs a file.
type Env string

const (
	EnvRequired    Env = "required"
	EnvOptional    Env = "optional"
	EnvUnsupported Env = "unsupported"
)

// Index is a validated modrinth.index.json.
type Index struct {
	VersionID string
	Name      string
	Files     []File
	// Dependencies maps "minecraft" and the loader key to versions.
	Dependencies map[string]string
}

// File is one file the index lists for download.
type File struct {
	// Path is relative to the data directory and passes CheckPath.
	Path string
	// SHA512 is 128 lowercase hex digits.
	SHA512 string
	// Server is EnvRequired when the index leaves it out.
	Server Env
	// Downloads are https URLs, tried in order.
	Downloads []string
	// Size is the fileSize the index gives, which SizeSlack allows for.
	Size int64
}

// Pack is an open, validated .mrpack.
type Pack struct {
	index     *Index
	overrides []override
}

type override struct {
	rel string
	f   *zip.File
}

// rawIndex is the index as written. Pointers tell missing fields.
type rawIndex struct {
	FormatVersion *int              `json:"formatVersion"`
	Game          string            `json:"game"`
	VersionID     string            `json:"versionId"`
	Name          string            `json:"name"`
	Files         []rawFile         `json:"files"`
	Dependencies  map[string]string `json:"dependencies"`
}

type rawFile struct {
	Path   string            `json:"path"`
	Hashes map[string]string `json:"hashes"`
	Env    *struct {
		Server Env `json:"server"`
	} `json:"env"`
	Downloads []string `json:"downloads"`
	FileSize  *int64   `json:"fileSize"`
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Open reads the zip in r and validates its index and override entries.
// Every error wraps ErrInvalid.
func Open(r io.ReaderAt, size int64) (*Pack, error) {
	if err := zipguard.CheckJar(r, size); err != nil {
		return nil, invalid("%v", err)
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, invalid("reading zip: %v", err)
	}
	p := &Pack{}
	var indexFile *zip.File
	seen := map[string]bool{}
	for _, f := range zr.File {
		// Everything below sees the path as it is installed.
		f.Name = slashes(f.Name)
		if seen[f.Name] {
			return nil, invalid("zip entry %q is duplicated", f.Name)
		}
		seen[f.Name] = true
		if !local(f.Name) {
			return nil, invalid("zip entry %q escapes the zip", f.Name)
		}
		mode := f.Mode()
		if f.Name == IndexName {
			if !mode.IsRegular() {
				return nil, invalid("%s is not a regular file", IndexName)
			}
			indexFile = f
			continue
		}
		root := ""
		for _, r := range []string{OverridesDir, ServerOverridesDir} {
			if strings.HasPrefix(f.Name, r) {
				root = r
			}
		}
		if root == "" {
			continue // client-overrides/ and anything else
		}
		rel := strings.TrimPrefix(f.Name, root)
		if mode.IsDir() {
			if mode&fs.ModeType != fs.ModeDir {
				return nil, invalid("zip entry %q is not a regular file or directory", f.Name)
			}
			continue
		}
		if !mode.IsRegular() {
			return nil, invalid("zip entry %q is not a regular file", f.Name)
		}
		if err := checkPath(rel); err != nil {
			return nil, invalid("zip entry %q: %v", f.Name, err)
		}
		if len(p.overrides) >= MaxOverrides {
			return nil, invalid("more than %d override entries", MaxOverrides)
		}
		p.overrides = append(p.overrides, override{rel: rel, f: f})
	}
	if indexFile == nil {
		return nil, invalid("no %s at the root of the zip", IndexName)
	}
	ix, err := readIndex(indexFile)
	if err != nil {
		return nil, err
	}
	p.index = ix
	if err := p.checkClashes(); err != nil {
		return nil, err
	}
	return p, nil
}

// slashes returns a path with the backslashes that some Windows tools write,
// against both formats, as slashes. It comes before every check of a path.
// With GODEBUG=zipinsecurepath=0, archive/zip refuses such a pack first.
func slashes(p string) string { return strings.ReplaceAll(p, `\`, "/") }

// local reports whether a zip entry name, with slashes, stays inside the zip,
// as archive/zip's zipinsecurepath check does: an entry escaping it anywhere
// refuses the pack, whatever GODEBUG says.
func local(name string) bool {
	if strings.HasPrefix(name, "/") {
		return false
	}
	return !slices.Contains(strings.Split(name, "/"), "..")
}

func readIndex(f *zip.File) (*Index, error) {
	if f.UncompressedSize64 > MaxIndexBytes {
		return nil, invalid("%s is larger than %d bytes", IndexName, MaxIndexBytes)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, invalid("reading %s: %v", IndexName, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, MaxIndexBytes+1))
	if err != nil {
		return nil, invalid("reading %s: %v", IndexName, err)
	}
	if len(data) > MaxIndexBytes {
		return nil, invalid("%s is larger than %d bytes", IndexName, MaxIndexBytes)
	}
	return parseIndex(data)
}

var sha512Hex = regexp.MustCompile(`^[0-9a-fA-F]{128}$`)

// parseIndex parses and validates the index. JSON with invalid UTF-8, or
// anything after the object, is refused.
func parseIndex(data []byte) (*Index, error) {
	if !utf8.Valid(data) {
		return nil, invalid("%s is not UTF-8", IndexName)
	}
	var raw rawIndex
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, invalid("parsing %s: %v", IndexName, err)
	}
	if raw.FormatVersion == nil || *raw.FormatVersion != 1 {
		return nil, invalid("formatVersion must be 1")
	}
	if raw.Game != "minecraft" {
		return nil, invalid("game must be \"minecraft\", not %q", raw.Game)
	}
	if len(raw.Files) > MaxFiles {
		return nil, invalid("more than %d files", MaxFiles)
	}
	ix := &Index{
		VersionID: raw.VersionID, Name: raw.Name,
		Files: make([]File, 0, len(raw.Files)), Dependencies: raw.Dependencies,
	}
	at := map[string]int{}
	for i, rf := range raw.Files {
		rf.Path = slashes(rf.Path)
		f, err := checkFile(rf)
		if err != nil {
			return nil, invalid("files[%d] (%q): %v", i, rf.Path, err)
		}
		// The same content listed again is one file, which a server needs if
		// any entry says so. checkClashes refuses other content.
		if j, ok := at[f.Path]; ok && ix.Files[j].SHA512 == f.SHA512 {
			same := &ix.Files[j]
			if same.Server == EnvUnsupported || f.Server == EnvRequired {
				same.Server = f.Server
			}
			same.Size = max(same.Size, f.Size)
			continue
		}
		at[f.Path] = len(ix.Files)
		ix.Files = append(ix.Files, f)
	}
	return ix, nil
}

func checkFile(rf rawFile) (File, error) {
	if err := checkPath(rf.Path); err != nil {
		return File{}, err
	}
	sum := rf.Hashes["sha512"]
	if !sha512Hex.MatchString(sum) {
		return File{}, errors.New("no sha512 of 128 hex digits")
	}
	f := File{Path: rf.Path, SHA512: strings.ToLower(sum), Server: EnvRequired}
	if rf.Env != nil {
		switch rf.Env.Server {
		case EnvRequired, EnvOptional, EnvUnsupported:
			f.Server = rf.Env.Server
		case "":
		default:
			return File{}, fmt.Errorf("env.server %q is not required, optional or unsupported", rf.Env.Server)
		}
	}
	if n := len(rf.Downloads); n < 1 || n > MaxDownloads {
		return File{}, fmt.Errorf("%d download URLs, want 1 to %d", n, MaxDownloads)
	}
	for _, d := range rf.Downloads {
		if err := checkURL(d); err != nil {
			return File{}, err
		}
	}
	f.Downloads = rf.Downloads
	if rf.FileSize == nil || *rf.FileSize < 0 || *rf.FileSize > MaxFileBytes {
		return File{}, fmt.Errorf("fileSize must be between 0 and %d", MaxFileBytes)
	}
	f.Size = *rf.FileSize
	return f, nil
}

func checkURL(s string) error {
	if len(s) > MaxURLLength {
		return fmt.Errorf("a download URL is longer than %d characters", MaxURLLength)
	}
	u, err := url.Parse(s)
	switch {
	case err != nil:
		return errors.New("a download URL does not parse")
	case u.Scheme != "https" || u.Host == "" || u.Opaque != "":
		return errors.New("download URL is not https")
	case u.User != nil:
		return errors.New("a download URL carries credentials")
	}
	return nil
}

// checkClashes refuses a path given two contents, by the index or by both the
// index and an override, and a path that another one needs as a
// directory. The same path in overrides/ and server-overrides/ is fine:
// the later one wins.
func (p *Pack) checkClashes() error {
	paths := map[string]string{} // path → where it comes from
	for _, f := range p.index.Files {
		if _, dup := paths[f.Path]; dup {
			return invalid("path %q is listed twice", f.Path)
		}
		paths[f.Path] = "files"
	}
	for _, o := range p.overrides {
		switch paths[o.rel] {
		case "files":
			return invalid("path %q is both a file of the index and an override", o.rel)
		case "":
			paths[o.rel] = "overrides"
		}
	}
	for q := range paths {
		for dir := path.Dir(q); dir != "."; dir = path.Dir(dir) {
			if _, clash := paths[dir]; clash {
				return invalid("path %q is a file and the directory of %q", dir, q)
			}
		}
	}
	return nil
}

func (p *Pack) Index() *Index { return p.index }

// Overrides calls fn for every regular file under overrides/, then under
// server-overrides/, with its path relative to the data directory. A path
// can come twice; the later call wins.
func (p *Pack) Overrides(fn func(rel string, f *zip.File) error) error {
	for _, root := range []string{OverridesDir, ServerOverridesDir} {
		for _, o := range p.overrides {
			if strings.HasPrefix(o.f.Name, root) {
				if err := fn(o.rel, o.f); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Loader requires exactly one of fabric-loader, quilt-loader, forge or
// neoforge alongside minecraft. Errors wrap ErrIncompatible.
func (ix *Index) Loader() (runtimev1.SoftwareType, string, error) {
	var keys []string
	for k := range ix.Dependencies {
		if k != "minecraft" {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if len(keys) != 1 {
		return "", "", fmt.Errorf("%w: the pack must name exactly one loader, it names %q", ErrIncompatible, keys)
	}
	switch keys[0] {
	case "quilt-loader":
		return runtimev1.SoftwareQuilt, ix.Dependencies[keys[0]], nil
	case "fabric-loader":
		return runtimev1.SoftwareFabric, ix.Dependencies[keys[0]], nil
	case "forge":
		// Some packs give the version as Maven does, between game versions:
		// 1.7.10-10.13.4.1614-1.7.10.
		game, version := ix.Dependencies["minecraft"], ix.Dependencies[keys[0]]
		if game != "" {
			version = strings.TrimSuffix(strings.TrimPrefix(version, game+"-"), "-"+game)
		}
		return runtimev1.SoftwareForge, version, nil
	case "neoforge":
		return runtimev1.SoftwareNeoForge, ix.Dependencies[keys[0]], nil
	}
	return "", "", fmt.Errorf("%w: loader %q is not supported (fabric-loader, quilt-loader, forge, neoforge)", ErrIncompatible, keys[0])
}

// ServerFiles returns the files a dedicated server installs: all but
// those the index marks unsupported on servers, and those exclude
// matches (see Excluded). Reserved paths are left in; the caller skips
// them.
func (ix *Index) ServerFiles(exclude []string) []File {
	var out []File
	for _, f := range ix.Files {
		if f.Server != EnvUnsupported && !Excluded(f.Path, exclude) {
			out = append(out, f)
		}
	}
	return out
}

// Excluded reports whether a pattern (path.Match syntax) matches p or one
// of its parent directories, so "config/xaero" and "config/xaero/*" also
// exclude config/xaero/sub/file. A malformed pattern matches nothing.
func Excluded(p string, exclude []string) bool {
	for _, pat := range exclude {
		for q := p; q != "." && q != "/"; q = path.Dir(q) {
			if ok, _ := path.Match(pat, q); ok {
				return true
			}
		}
	}
	return false
}

var driveLetter = regexp.MustCompile(`^[A-Za-z]:`)

// CheckPath refuses a path that is not a clean, relative, slash-separated
// path inside the data directory. Errors wrap ErrInvalid.
func CheckPath(p string) error {
	if err := checkPath(p); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return nil
}

func checkPath(p string) error {
	bad := func(why string) error { return fmt.Errorf("path %q %s", p, why) }
	switch {
	case p == "":
		return errors.New("empty path")
	case len(p) > MaxPathBytes:
		return bad(fmt.Sprintf("is longer than %d bytes", MaxPathBytes))
	case !utf8.ValidString(p):
		return bad("is not UTF-8")
	case strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' }):
		return bad("contains a backslash or a control character")
	case strings.HasPrefix(p, "/"):
		return bad("is absolute")
	case driveLetter.MatchString(p):
		return bad("starts with a drive letter")
	}
	segs := strings.Split(p, "/")
	if len(segs) > MaxPathSegments {
		return bad(fmt.Sprintf("has more than %d segments", MaxPathSegments))
	}
	for _, s := range segs {
		if s == "" || s == "." || s == ".." {
			return bad("has an empty, . or .. segment")
		}
	}
	return nil
}

// reservedDirs and reservedFiles belong to the runtime, the operator or
// the server's own state. world is the level directory the runtime
// enforces.
var (
	reservedDirs  = []string{".qumine", "cache", "logs", "libraries", "versions", "crash-reports"}
	reservedFiles = []string{
		"server.properties", "eula.txt",
		"ops.json", "whitelist.json", "banned-players.json", "banned-ips.json", "usercache.json",
		"ops.txt", "white-list.txt", "banned-players.txt", "banned-ips.txt",
	}
	worldAllowed = []string{"world/datapacks", "world/serverconfig"}
)

// Reserved reports whether a pack must never write p, a path that passed
// CheckPath: the runtime skips it with a log line.
func Reserved(p string) bool {
	under := func(dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }
	if slices.Contains(reservedFiles, p) || slices.ContainsFunc(reservedDirs, under) {
		return true
	}
	if under("world") {
		for _, d := range worldAllowed {
			if strings.HasPrefix(p, d+"/") {
				return false
			}
		}
		return true
	}
	return false
}
