package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

type member struct {
	name     string
	body     string
	typ      byte // tar type flag; 0 = regular
	linkname string
}

func tarBytes(t *testing.T, members []member) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, m := range members {
		h := &tar.Header{Name: m.name, Mode: 0o644, ModTime: time.Unix(1700000000, 0), Typeflag: m.typ, Linkname: m.linkname}
		switch m.typ {
		case 0, tar.TypeReg:
			h.Typeflag = tar.TypeReg
			h.Size = int64(len(m.body))
		case tar.TypeDir:
			h.Mode = 0o755
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(m.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	tw.Close()
	return buf.Bytes()
}

func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write(b)
	gw.Close()
	return buf.Bytes()
}

func zstdBytes(b []byte) []byte {
	var buf bytes.Buffer
	zw, _ := zstd.NewWriter(&buf)
	_, _ = zw.Write(b)
	zw.Close()
	return buf.Bytes()
}

func zipBytes(t *testing.T, members []member) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, m := range members {
		h := &zip.FileHeader{Name: m.name, Method: zip.Deflate}
		switch m.typ {
		case tar.TypeSymlink:
			h.SetMode(fs.ModeSymlink | 0o777)
			w, _ := zw.CreateHeader(h)
			if _, err := w.Write([]byte(m.linkname)); err != nil {
				t.Fatal(err)
			}
			continue
		case tar.TypeFifo:
			h.SetMode(fs.ModeNamedPipe | 0o644)
		case tar.TypeDir:
			h.SetMode(fs.ModeDir | 0o755)
		default:
			h.SetMode(0o644)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(m.body)); err != nil {
			t.Fatal(err)
		}
	}
	zw.Close()
	return buf.Bytes()
}

func writeTemp(t *testing.T, data []byte) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "archive")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func extract(t *testing.T, data []byte, limit int64) (string, Result, error) {
	t.Helper()
	dst := t.TempDir()
	res, err := Extract(t.Context(), writeTemp(t, data), dst, Options{MaxBytes: limit})
	return dst, res, err
}

func listTree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		if d.Type()&fs.ModeSymlink != 0 {
			target, _ := os.Readlink(p)
			rel += " -> " + target
		} else if d.IsDir() {
			rel += "/"
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	}); err != nil {
		t.Error(err)
	}
	slices.Sort(out)
	return out
}

var serverTree = []member{
	{name: "server.properties", body: "level-name=world\n"},
	{name: "world/", typ: tar.TypeDir},
	{name: "world/level.dat", body: "nbt"},
	{name: "world/region/r.0.0.mca", body: "region"},
	{name: "plugins/x.jar", body: "jar"},
}

func TestExtractFormats(t *testing.T) {
	plain := tarBytes(t, serverTree)
	for name, data := range map[string][]byte{
		"tar":     plain,
		"tar.gz":  gzipBytes(plain),
		"tar.zst": zstdBytes(plain),
		"zip":     zipBytes(t, serverTree),
	} {
		t.Run(name, func(t *testing.T) {
			dst, res, err := extract(t, data, 1<<30)
			if err != nil {
				t.Fatal(err)
			}
			if string(res.Format) != name {
				t.Errorf("format = %s", res.Format)
			}
			got := strings.Join(listTree(t, dst), ",")
			want := "plugins/,plugins/x.jar,server.properties,world/,world/level.dat,world/region/,world/region/r.0.0.mca"
			if got != want {
				t.Errorf("tree = %s", got)
			}
			if b, _ := os.ReadFile(filepath.Join(dst, "world/region/r.0.0.mca")); string(b) != "region" {
				t.Errorf("content = %q", b)
			}
		})
	}
}

func TestExtractRejectsUnsafeEntries(t *testing.T) {
	cases := map[string][]member{
		"dotdot":             {{name: "a/../../evil", body: "x"}},
		"absolute":           {{name: "/etc/passwd", body: "x"}},
		"backslash dotdot":   {{name: `a\..\..\evil`, body: "x"}},
		"drive letter":       {{name: "C:/Windows/x", body: "x"}},
		"symlink absolute":   {{name: "link", typ: tar.TypeSymlink, linkname: "/etc"}},
		"symlink escape":     {{name: "a/link", typ: tar.TypeSymlink, linkname: "../../etc"}},
		"symlink chain":      {{name: "up", typ: tar.TypeSymlink, linkname: "."}, {name: "sub/", typ: tar.TypeDir}, {name: "sub/x", typ: tar.TypeSymlink, linkname: "../up/.."}},
		"write through link": {{name: "d", typ: tar.TypeSymlink, linkname: "real"}, {name: "real/", typ: tar.TypeDir}, {name: "d/file", body: "x"}},
		"hardlink outside":   {{name: "h", typ: tar.TypeLink, linkname: "../../etc/passwd"}},
		"hardlink missing":   {{name: "h", typ: tar.TypeLink, linkname: "nothing"}},
		"device":             {{name: "dev", typ: tar.TypeChar}},
	}
	for name, members := range cases {
		t.Run(name, func(t *testing.T) {
			dst, _, err := extract(t, tarBytes(t, members), 1<<30)
			if !errors.Is(err, errUnsafe) {
				t.Fatalf("err = %v, want errUnsafe", err)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(dst), "evil")); err == nil {
				t.Fatal("escaped the destination")
			}
		})
	}
}

func TestExtractRejectsUnsafeZip(t *testing.T) {
	for name, members := range map[string][]member{
		"zip symlink out": {{name: "l", typ: tar.TypeSymlink, linkname: "../outside"}},
		"zip fifo":        {{name: "p", typ: tar.TypeFifo}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := extract(t, zipBytes(t, members), 1<<30)
			if !errors.Is(err, errUnsafe) {
				t.Fatalf("err = %v, want errUnsafe", err)
			}
		})
	}
}

func TestExtractAllowsInternalLinks(t *testing.T) {
	members := []member{
		{name: "data/", typ: tar.TypeDir},
		{name: "data/real.txt", body: "hello"},
		{name: "data/link.txt", typ: tar.TypeSymlink, linkname: "real.txt"},
		{name: "other/up.txt", typ: tar.TypeSymlink, linkname: "../data/real.txt"},
		{name: "data/hard.txt", typ: tar.TypeLink, linkname: "data/real.txt"},
		{name: "data/replaced.txt", typ: tar.TypeSymlink, linkname: "real.txt"},
		{name: "data/replaced.txt", body: "replacement"},
	}
	dst, _, err := extract(t, tarBytes(t, members), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"data/link.txt", "other/up.txt", "data/hard.txt"} {
		if b, err := os.ReadFile(filepath.Join(dst, p)); err != nil || string(b) != "hello" {
			t.Errorf("%s: %q %v", p, b, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dst, "data/replaced.txt")); err != nil || string(b) != "replacement" {
		t.Errorf("replacement: %q %v", b, err)
	}
}

// A restore's sentinel and download stay as they are, so a killed
// extraction is always recognized; the agent's other state travels.
func TestExtractLeavesTheRestoreAlone(t *testing.T) {
	dst := t.TempDir()
	if err := os.WriteFile(filepath.Join(dst, "existing"), []byte("preexisting"), 0644); err != nil {
		t.Fatal(err)
	}
	link := tarBytes(t, []member{{name: "copy", typ: tar.TypeLink, linkname: "existing"}})
	if _, err := Extract(t.Context(), writeTemp(t, link), dst, Options{MaxBytes: 1 << 30}); !errors.Is(err, errUnsafe) {
		t.Fatalf("link to a file outside this archive: %v", err)
	}
	for p, body := range map[string]string{".qumine/restoring": "", ".qumine/tmp/download": "archive"} {
		if err := os.MkdirAll(filepath.Join(dst, filepath.Dir(p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, p), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data := tarBytes(t, []member{
		{name: "server.properties", body: "x"},
		{name: ".qumine/addons.json", body: "{}"},
		{name: ".qumine/restoring", body: "from the archive"},
		{name: ".qumine/host.lock", body: "survival-0"},
		{name: ".qumine/tmp/download", body: "from the archive"},
	})
	if _, err := Extract(t.Context(), writeTemp(t, data), dst, Options{MaxBytes: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, ".qumine/host.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an archive says whose volume this is: %v", err)
	}
	for p, want := range map[string]string{".qumine/restoring": "", ".qumine/tmp/download": "archive", ".qumine/addons.json": "{}"} {
		if b, err := os.ReadFile(filepath.Join(dst, p)); err != nil || string(b) != want {
			t.Errorf("%s = %q %v, want %q", p, b, err, want)
		}
	}
}

func TestExtractSizeLimit(t *testing.T) {
	big := strings.Repeat("a", 10000)
	data := tarBytes(t, []member{{name: "a", body: big}, {name: "b", body: big}})
	if _, _, err := extract(t, data, 15000); !errors.Is(err, errTooLarge) {
		t.Fatalf("err = %v, want errTooLarge", err)
	}
	if _, res, err := extract(t, data, 20000); err != nil || res.Bytes != 20000 {
		t.Fatalf("exact limit: %v %d", err, res.Bytes)
	}
	skipped := tarBytes(t, []member{{name: "__MACOSX/metadata", body: big}})
	for _, compressed := range [][]byte{gzipBytes(skipped), zstdBytes(skipped)} {
		if _, _, err := extract(t, compressed, int64(len(big)-1)); !errors.Is(err, errTooLarge) {
			t.Fatalf("skipped tar payload: %v", err)
		}
	}
	// A zip bomb: tiny compressed, large uncompressed. The limit counts
	// what is actually written, not what the headers claim.
	bomb := zipBytes(t, []member{{name: "bomb", body: strings.Repeat("\x00", 5<<20)}})
	if len(bomb) > 100<<10 {
		t.Fatalf("bomb is %d bytes", len(bomb))
	}
	if _, _, err := extract(t, bomb, 1<<20); !errors.Is(err, errTooLarge) {
		t.Fatalf("bomb err = %v", err)
	}
	// The decoder allocates the window a zstd frame declares (zstd --long:
	// 128 MiB) at once, beyond the agent's memory limit. The frame header
	// declares 1<<27 bytes, and one raw last block holds the tar.
	tb := tarBytes(t, []member{{name: "a", body: "a"}})
	block := len(tb)<<3 | 1
	wide := append([]byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, (27 - 10) << 3, byte(block), byte(block >> 8), byte(block >> 16)}, tb...)
	if _, _, err := extract(t, wide, 1<<30); !errors.Is(err, errTooLarge) {
		t.Fatalf("128 MiB window err = %v", err)
	}
}

func TestLayouts(t *testing.T) {
	cases := []struct {
		name    string
		members []member
		want    string
	}{
		{"strip folder with server.properties", []member{
			{name: "MyServer/server.properties", body: "x"}, {name: "MyServer/world/level.dat", body: "x"},
		}, "server.properties,world/,world/level.dat"},
		{"strip folder with a world inside", []member{
			{name: "export/world/level.dat", body: "x"}, {name: "export/world_nether/DIM-1/r", body: "x"},
		}, "world/,world/level.dat,world_nether/,world_nether/DIM-1/,world_nether/DIM-1/r"},
		{"Bedrock worlds folder stays", []member{
			{name: "worlds/world/level.dat", body: "x"}, {name: "worlds/world/db/CURRENT", body: "x"},
		}, "worlds/,worlds/world/,worlds/world/db/,worlds/world/db/CURRENT,worlds/world/level.dat"},
		{"Bedrock worlds folder with a custom name stays", []member{
			{name: "worlds/Bedrock level/level.dat", body: "x"}, {name: "worlds/Bedrock level/db/CURRENT", body: "x"},
		}, "worlds/,worlds/Bedrock level/,worlds/Bedrock level/db/,worlds/Bedrock level/db/CURRENT,worlds/Bedrock level/level.dat"},
		{"mcworld file", []member{
			{name: "db/CURRENT", body: "x"}, {name: "level.dat", body: "x"}, {name: "levelname.txt", body: "x"},
		}, "worlds/,worlds/world/,worlds/world/db/,worlds/world/db/CURRENT,worlds/world/level.dat,worlds/world/levelname.txt"},
		{"Bedrock world folder named world", []member{
			{name: "world/"}, {name: "world/level.dat", body: "x"}, {name: "world/db/CURRENT", body: "x"},
		}, "worlds/,worlds/world/,worlds/world/db/,worlds/world/db/CURRENT,worlds/world/level.dat"},
		{"strip a folder around Bedrock's worlds", []member{
			{name: "backup/worlds/My World/level.dat", body: "x"}, {name: "backup/worlds/My World/db/CURRENT", body: "x"},
		}, "worlds/,worlds/My World/,worlds/My World/db/,worlds/My World/db/CURRENT,worlds/My World/level.dat"},
		{"strip a folder of Java worlds named worlds", []member{
			{name: "worlds/world/level.dat", body: "x"}, {name: "worlds/world_nether/DIM-1/r", body: "x"},
		}, "world/,world/level.dat,world_nether/,world_nether/DIM-1/,world_nether/DIM-1/r"},
		{"world folder becomes world", []member{
			{name: "Singleplayer World/level.dat", body: "x"}, {name: "Singleplayer World/region/r.0.0.mca", body: "x"},
		}, "world/,world/level.dat,world/region/,world/region/r.0.0.mca"},
		{"world at the archive root becomes world", []member{
			{name: "level.dat", body: "x"}, {name: "region/r.0.0.mca", body: "x"},
		}, "world/,world/level.dat,world/region/,world/region/r.0.0.mca"},
		{"what a crash left of a world folder", []member{
			{name: "Singleplayer World/level.dat_old", body: "x"}, {name: "Singleplayer World/region/r.0.0.mca", body: "x"},
		}, "world/,world/level.dat_old,world/region/,world/region/r.0.0.mca"},
		{"what a crash left at the archive root", []member{
			{name: "level.dat_old", body: "x"}, {name: "region/r.0.0.mca", body: "x"},
		}, "world/,world/level.dat_old,world/region/,world/region/r.0.0.mca"},
		{"strip a folder around what a crash left", []member{
			{name: "export/survival/level.dat_old", body: "x"}, {name: "export/survival/region/r.0.0.mca", body: "x"},
		}, "survival/,survival/level.dat_old,survival/region/,survival/region/r.0.0.mca"},
		{"world folder named world stays", []member{
			{name: "world/level.dat", body: "x"},
		}, "world/,world/level.dat"},
		{"single folder without markers stays", []member{
			{name: "plugins/a.jar", body: "x"},
		}, "plugins/,plugins/a.jar"},
		{"macOS junk and lost+found skipped", []member{
			{name: "__MACOSX/MyServer/._server.properties", body: "x"},
			{name: "MyServer/server.properties", body: "x"},
			{name: "MyServer/lost+found/x", body: "x"},
		}, "server.properties"},
		{"dot slash prefix", []member{{name: "./server.properties", body: "x"}, {name: "./world/level.dat", body: "x"}},
			"server.properties,world/,world/level.dat"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dst, _, err := extract(t, zipBytes(t, c.members), 1<<30)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(listTree(t, dst), ","); got != c.want {
				t.Errorf("tree = %s\nwant   %s", got, c.want)
			}
		})
	}
}

func TestCreateRoundTrip(t *testing.T) {
	src := t.TempDir()
	files := map[string]string{
		"server.properties":                  "level-name=world\n",
		"world/level.dat":                    "nbt",
		"world/session.lock":                 "lock",
		"world/.big.zip.upload-0123456789ab": "half an upload",
		"world/.big.zip.upload-notes":        "a user's file",
		"world/region/r.0.0.mca":             strings.Repeat("r", 100000),
		"logs/latest.log":                    "log",
		"cache/qumine/addons/x":              "cached",
		"libraries/a.jar":                    "lib",
		"versions/v.jar":                     "ver",
		"crash-reports/c.txt":                "crash",
		"lost+found/x":                       "fsck",
		".qumine/addons.json":                "{}",
		".qumine/tmp/download":               "partial",
		"plugins/Plugin/config.yml":          "a: 1",
		"plugins/.paper-remapped/x":          "remapped",
		"plugins/logs/kept.txt":              "nested logs dirs are kept",
		// The mod loaders' caches; their own folders stay for detection.
		".fabric/remappedJars/minecraft-1.21.1-0.20.1/server-intermediary.jar": "remapped",
		".fabric/processedMods/mixinextras-0.5.5.jar":                          "jar-in-jar",
		".fabric/kept.txt": "kept",
		".cache/quilt_loader/transform-cache-server/files.zip": "transformed",
		".cache/quilt_loader/remappedJars/server.jar":          "remapped",
		".cache/quilt_loader/kept.txt":                         "user-owned",
		".cache/jij/0123abcd/mixinextras.jar":                  "jar-in-jar",
		".cache/kept.txt":                                      "kept",
		"mods/sodium.jar":                                      "mod",
		".qumine/software.json":                                "{}",
	}
	for p, body := range files {
		full := filepath.Join(src, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(src, "emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}
	refused := map[string]string{"shared.jar": "/plugins/shared.jar", "world/outside": "../../x", "plugins/chain": "../up/.."}
	links := map[string]string{"world/link.dat": "level.dat", "up": "."}
	maps.Copy(links, refused)
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
	}

	var buf, log bytes.Buffer
	if err := CreateLogged(t.Context(), src, &buf, slog.New(slog.NewTextHandler(&log, nil))); err != nil {
		t.Fatal(err)
	}
	for name := range refused {
		if !strings.Contains(log.String(), "path="+name+" ") {
			t.Errorf("no log of the skipped link %s: %s", name, &log)
		}
	}
	dst, res, err := extract(t, buf.Bytes(), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if res.Format != FormatTarZst {
		t.Errorf("format = %s", res.Format)
	}
	got := strings.Join(listTree(t, dst), ",")
	want := ".cache/,.cache/kept.txt,.cache/quilt_loader/,.cache/quilt_loader/kept.txt,.fabric/,.fabric/kept.txt,.qumine/,.qumine/addons.json,.qumine/software.json,emptydir/,mods/,mods/sodium.jar,plugins/,plugins/Plugin/,plugins/Plugin/config.yml,plugins/logs/,plugins/logs/kept.txt," +
		"server.properties,up -> .,world/,world/.big.zip.upload-notes,world/level.dat,world/link.dat -> level.dat,world/region/,world/region/r.0.0.mca"
	if got != want {
		t.Errorf("tree = %s\nwant   %s", got, want)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "world/region/r.0.0.mca")); len(b) != 100000 {
		t.Errorf("region size %d", len(b))
	}
}

// Plugins keep creating and removing their own files during a live backup.
func TestCreateSkipsWhatVanished(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "kept"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dir, link := filepath.Join(src, "dir"), filepath.Join(src, "link")
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = os.Mkdir(dir, 0o755), os.Symlink("kept", link)
				_, _ = os.Remove(dir), os.Remove(link)
			}
		}
	}()
	defer func() { close(stop); <-done }()
	for range 500 {
		if err := Create(t.Context(), src, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
}

// cancelWriter runs onHeader at its first write, cancels once it has been
// given more than a tar header and counts what it was given.
type cancelWriter struct {
	cancel   context.CancelFunc
	onHeader func()
	n        int
}

func (w *cancelWriter) Write(p []byte) (int, error) {
	if w.n == 0 && w.onHeader != nil {
		w.onHeader()
	}
	w.n += len(p)
	if w.n > 4<<10 {
		w.cancel()
	}
	return len(p), nil
}

// A cancelled backup stops inside a large file instead of reading it, or
// padding what it lost, to the end.
func TestCreateStopsInsideAFile(t *testing.T) {
	for name, shrink := range map[string]bool{"reading": false, "padding a file that shrank": true} {
		t.Run(name, func(t *testing.T) {
			src := t.TempDir()
			big := filepath.Join(src, "big")
			if err := os.WriteFile(big, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(big, 64<<20); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(src)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			ctx, cancel := context.WithCancel(t.Context())
			w := &cancelWriter{cancel: cancel}
			if shrink {
				w.onHeader = func() {
					if err := os.Truncate(big, 0); err != nil {
						t.Error(err)
					}
				}
			}
			if err := addFile(ctx, root, &backupWriter{Writer: tar.NewWriter(w)}, "big", make([]byte, 32<<10)); !errors.Is(err, context.Canceled) || w.n > 1<<20 {
				t.Fatalf("err = %v after %d bytes", err, w.n)
			}
		})
	}
}

// A FIFO would block a reader forever.
func TestCreateSkipsSpecialFiles(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(src, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := Create(t.Context(), src, &buf); err != nil {
		t.Fatal(err)
	}
	dst, _, err := extract(t, buf.Bytes(), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(listTree(t, dst), ","); got != "a.txt" {
		t.Errorf("tree = %s", got)
	}
}
