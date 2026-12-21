package catalog

import (
	"archive/zip"
	"bytes"
	"crypto/sha512"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func pinFixture(t *testing.T, name, entry, content string) (string, []byte) {
	t.Helper()
	var data bytes.Buffer
	z := zip.NewWriter(&data)
	w, err := z.Create(entry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(w, content); err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), name)
	if err = os.WriteFile(file, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return file, data.Bytes()
}

const pinIndex = `{"formatVersion":1,"game":"minecraft","versionId":"1","name":"Trial","dependencies":{"minecraft":"1.21.1","fabric-loader":"0.20.1"},"files":[]}`

func TestPin(t *testing.T) {
	const source = "https://example.org/download"
	for _, tc := range []struct {
		name, entry, body string
		opts              Pin
		want              string
	}{
		{"trial.mrpack", "modrinth.index.json", pinIndex, Pin{URL: source}, "loaderVersion: 0.20.1"},
		{"server.zip", "nested/mods/test.jar", "mod", Pin{Claim: "imports", Target: "forge:1.20.1@47.4.28"}, "existingClaim: imports"},
		{"test.jar", "plugin.yml", "name: test", Pin{URL: source, Target: "paper:26.3", Name: "Test"}, "kind: Plugin"},
		{"mod.jar", "fabric.mod.json", "{}", Pin{URL: source, Target: "fabric:1.21.1@0.20.1", Name: "Mod"}, "kind: Mod"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, b := pinFixture(t, tc.name, tc.entry, tc.body)
			var out bytes.Buffer
			if err := tc.opts.Run(t.Context(), []string{file}, &out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), tc.want) || !strings.Contains(out.String(), fmt.Sprintf("sha512:%x", sha512.Sum512(b))) || strings.Contains(out.String(), filepath.Dir(file)) || strings.Contains(out.String(), "eulaAccepted") {
				t.Fatal(out.String())
			}
			if helm := os.Getenv("HELM"); helm != "" {
				cmd := exec.Command(helm, "template", "test", "../charts/server", "--kube-version", "1.35.0", "--set", "eulaAccepted=true", "-f", "-")
				cmd.Stdin = &out
				if log, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, log)
				}
			}
		})
	}
}

func TestPinRefusesUncheckedInput(t *testing.T) {
	file, _ := pinFixture(t, "server.zip", "mods/test.jar", "mod")
	for _, opts := range []Pin{
		{Target: "forge:1.20.1@47.4.28"},
		{Claim: "imports", Target: "forge:1.20.1"},
		{Claim: "imports", Target: "forge:1.20.1@47.4.28", URL: "https://example.org/file"},
		{URL: "https://secret@example.org/file", Target: "forge:1.20.1@47.4.28"},
		{URL: "https://example.org/file?secret", Target: "forge:1.20.1@47.4.28"},
	} {
		var out bytes.Buffer
		if err := opts.Run(t.Context(), []string{file}, &out); err == nil || strings.Contains(err.Error(), "secret") || out.Len() != 0 {
			t.Fatalf("unexpected result %v %s", err, &out)
		}
	}
}

func TestPinRejectsIncompatibleContent(t *testing.T) {
	const source = "https://example.org/download"
	for _, tc := range []struct {
		name, entry, body string
		opts              Pin
	}{
		{"client.zip", "manifest.json", "{}", Pin{URL: source, Target: "forge:1.20.1@47.4.28"}},
		{"wrong.jar", "META-INF/mods.toml", "", Pin{URL: source, Target: "fabric:1.21.1@0.20.1", Name: "Wrong"}},
		{"missing.mrpack", "modrinth.index.json", strings.Replace(pinIndex, `,"fabric-loader":"0.20.1"`, "", 1), Pin{URL: source}},
	} {
		file, _ := pinFixture(t, tc.name, tc.entry, tc.body)
		var out bytes.Buffer
		if err := tc.opts.Run(t.Context(), []string{file}, &out); err == nil || out.Len() != 0 {
			t.Fatalf("accepted %s: %s", tc.name, &out)
		}
	}
}

type pinTransport map[string]string

func (m pinTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	b, ok := m[r.URL.String()]
	if !ok {
		return nil, fmt.Errorf("unexpected URL %s", r.URL)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(b)), ContentLength: int64(len(b))}, nil
}

func TestPinModrinth(t *testing.T) {
	_, b := pinFixture(t, "test.mrpack", "modrinth.index.json", pinIndex)
	const page = "https://modrinth.com/modpack/trial/version/abc"
	const api = "https://api.modrinth.com/v2/project/trial/version/abc"
	const cdn = "https://cdn.modrinth.com/data/project/versions/abc/test.mrpack"
	file := fmt.Sprintf(`{"url":%q,"primary":true,"hashes":{"sha512":"%x"}}`, cdn, sha512.Sum512(b))
	transport := pinTransport{cdn: string(b)}
	var p Pin
	p.Downloader.Client = &http.Client{Transport: transport}
	for _, tc := range []struct{ files, content, wantErr string }{
		{file, string(b), ""},
		{file + "," + file, string(b), "ambiguous"},
		{strings.Replace(file, "cdn.modrinth.com", "secret.example", 1), string(b), "exact Modrinth"},
		{file, "changed", "verify"},
	} {
		transport[api] = `{"id":"abc","project_id":"project","files":[` + tc.files + `]}`
		transport[cdn] = tc.content
		var out bytes.Buffer
		err := p.Run(t.Context(), []string{page}, &out)
		if tc.wantErr == "" {
			if err != nil || !strings.Contains(out.String(), cdn) {
				t.Fatalf("%v %s", err, &out)
			}
		} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) || out.Len() != 0 || strings.Contains(err.Error(), "secret") {
			t.Fatalf("%v %s", err, &out)
		}
	}
}
