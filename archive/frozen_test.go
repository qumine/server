package archive

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestCreateFrozen(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(body), 0o640)); err != nil {
			t.Fatal(err)
		}
	}
	write("a/kept", "before")
	write("a/sub/empty", "")
	write("a/skipped.lock", "x")
	write("gone/file", "still here")
	write("rest/file", "rest")
	write("single", "before")
	if err := errors.Join(os.Symlink("../rest", filepath.Join(dir, "a/link")), os.Symlink("/etc", filepath.Join(dir, "a/out"))); err != nil {
		t.Fatal(err)
	}
	spool, err := os.Create(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	z, err := Freeze(t.Context(), dir, []string{"a", "gone", "later", "single"}, spool)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := os.Stat(filepath.Join(dir, "a/kept"))
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := z.Version("a/kept"); !ok || v != VersionOf(kept) {
		t.Errorf("Version = %v, %v", v, ok)
	}
	for _, name := range []string{"a", "a/link", "a/skipped.lock", "later/file"} {
		if _, ok := z.Version(name); ok {
			t.Errorf("%s was read as a file", name)
		}
	}

	write("a/kept", "a longer text after")
	write("a/new", "new")
	write("later/file", "new")
	write("rest/new", "new")
	write("single", "after")
	if err := os.RemoveAll(filepath.Join(dir, "gone")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := CreateFrozen(t.Context(), dir, &out, slog.New(slog.DiscardHandler), z); err != nil {
		t.Fatal(err)
	}
	zr, err := zstd.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	var got []string
	for tr := tar.NewReader(zr); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, h.Name+"="+h.Linkname+string(body))
	}
	want := []string{"a/=", "a/kept=before", "a/sub/=", "a/sub/empty=", "rest/=", "rest/file=rest", "rest/new=new", "single=before", "gone/=", "gone/file=still here", "a/link=../rest"}
	if !slices.Equal(got, want) {
		t.Errorf("archive has %q, want %q", got, want)
	}
}
