package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	runtimev1 "github.com/qumine/server/api/runtime/v1"
	"github.com/qumine/server/archive"
	"github.com/qumine/server/datadir"
)

func TestVerify(t *testing.T) {
	level, err := os.ReadFile("../../world/testdata/level.dat")
	if err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	for _, tc := range []struct{ name, path, content string }{
		{"custom world", "survival/level.dat", string(level)},
		{"marker only", "", ""},
		{"empty native", "worlds/world/level.dat", ""},
		{"bedrock", "worlds/world/level.dat", "native fixture"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{
				"server.properties":    "level-name=survival\n",
				datadir.SoftwareMarker: `{"type":"Fabric","version":"26.3","loaderVersion":"0.18.0","build":"../unsafe","buildSHA256":"untrusted"}`,
				"padding":              strings.Repeat("x", 65536),
			}
			if tc.path != "" {
				files[tc.path] = tc.content
			}
			for name, content := range files {
				p := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var buf bytes.Buffer
			if err := archive.Create(t.Context(), dir, &buf); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "backup.tar.zst")
			if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			checksum := fmt.Sprintf("sha256:%x", sha256.Sum256(buf.Bytes()))
			const limit = 1 << 20
			got, err := verify(path, checksum, limit)
			switch tc.name {
			case "custom world":
				want := runtimev1.Software{Type: runtimev1.SoftwareFabric, Version: "26.3", LoaderVersion: "0.18.0"}
				if err != nil || got.World.SoftwareType != "Fabric" || got.World.DataVersion != 5023 || got.Pins == nil || *got.Pins != want {
					t.Fatalf("report %+v pins %+v, err %v", got, got.Pins, err)
				}
				for _, bad := range []struct {
					sum  string
					max  int64
					want string
				}{
					{"sha256:" + strings.Repeat("0", 64), limit, "checksum mismatch"},
					{checksum, int64(buf.Len() - 1), "exceeds -max-bytes"},
					{checksum, int64(buf.Len()), "size limit"},
				} {
					if _, err := verify(path, bad.sum, bad.max); err == nil || !strings.Contains(err.Error(), bad.want) {
						t.Errorf("want %q, got %v", bad.want, err)
					}
				}
			case "bedrock":
				if err != nil || got.World.SoftwareType != "Bedrock" {
					t.Fatalf("%+v, %v", got, err)
				}
			default:
				if err == nil {
					t.Fatal("accepted missing or empty world")
				}
			}
			if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, buf.Bytes()) {
				t.Fatal("input changed")
			}
		})
	}
	if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
		t.Fatalf("scratch: %v, %v", entries, err)
	}
}
