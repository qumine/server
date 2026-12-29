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
	"strings"
	"testing"
	"time"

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
	spool, err := os.Create(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	z, err := Freeze(t.Context(), dir, []string{"a", "gone", "later"}, spool)
	if err != nil {
		t.Fatal(err)
	}
	if !z.Has("a/kept") || z.Has("a/skipped.lock") || z.Has("later/file") {
		t.Error("Has is wrong")
	}
	if name, ok := z.NewerThan(time.Now().Add(-time.Hour)); !ok || !strings.Contains(name, "/") {
		t.Errorf("NewerThan = %q, %v", name, ok)
	}
	if name, ok := z.NewerThan(time.Now().Add(time.Hour)); ok {
		t.Errorf("%s is newer than the future", name)
	}

	write("a/kept", "a longer text after")
	write("a/new", "new")
	write("later/file", "new")
	write("rest/new", "new")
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
		got = append(got, h.Name+"="+string(body))
	}
	want := []string{"a/=", "a/kept=before", "a/sub/=", "a/sub/empty=", "rest/=", "rest/file=rest", "rest/new=new", "gone/=", "gone/file=still here"}
	if !slices.Equal(got, want) {
		t.Errorf("archive has %q, want %q", got, want)
	}
}
