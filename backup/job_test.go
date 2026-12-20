package backup

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/fakes3"
	"github.com/qumine/server/fetch"
)

func runJob(t *testing.T, opts JobOptions, req agentv1.JobRequest) (int, agentv1.JobResult) {
	t.Helper()
	opts.RequestPath = filepath.Join(t.TempDir(), "request.json")
	opts.TerminationPath = filepath.Join(t.TempDir(), "termination-log")
	data, _ := json.Marshal(req)
	if err := os.WriteFile(opts.RequestPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	code := RunJob(t.Context(), opts)
	data, err := os.ReadFile(opts.TerminationPath)
	if err != nil {
		t.Fatal(err)
	}
	var res agentv1.JobResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("%s: %v", data, err)
	}
	return code, res
}

// TestBackupAndRestoreJobs runs a backup Job on a stopped data directory,
// then a restore Job of that archive into an empty one.
func TestBackupAndRestoreJobs(t *testing.T) {
	src := t.TempDir()
	for _, d := range []string{"world", ".qumine"} {
		if err := os.MkdirAll(filepath.Join(src, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "world/level.dat"), levelDat(t), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"world/region", "world/DIM-1/region", "world/DIM-1/poi", "world/DIM1/region"} {
		path := filepath.Join(src, dir)
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "r.0.0.mca"), []byte("fixture"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	s3 := fakes3.New(t)
	code, res := runJob(t, JobOptions{DataDir: src, UploadClient: s3.Client()}, agentv1.JobRequest{Backup: &agentv1.BackupRequest{
		ID: "job-1", Upload: agentv1.Upload{PartURLs: s3.PartURLs("https://s3.example", 10), PartSize: agentv1.MinPartSize, MaxBytes: 1 << 30}}})
	if code != 0 || res.Phase != agentv1.PhaseSucceeded || res.Backup == nil || res.Backup.SizeBytes != int64(len(s3.Object(t))) {
		t.Fatalf("backup job: code %d, %+v", code, res)
	}

	obj := s3.Object(t)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(obj) }))
	restore := agentv1.JobRequest{Restore: &agentv1.RestoreRequest{
		URL: "https://store.example/a?sig=1", Checksum: "sha256:" + res.Backup.SHA256, MaxBytes: 1 << 30}}
	code, res = runJob(t, JobOptions{DataDir: t.TempDir(), Downloader: fetch.Downloader{Client: srv.Client()}}, restore)
	if code != 0 || res.Phase != agentv1.PhaseSucceeded || res.Restore == nil || res.Restore.World.DataVersion != 5023 {
		t.Fatalf("restore job: code %d, %+v", code, res)
	}

	dst := t.TempDir()
	restore.Restore.ResetDimension = "nether"
	code, res = runJob(t, JobOptions{DataDir: dst, Downloader: fetch.Downloader{Client: srv.Client()}}, restore)
	if code != 0 || res.Restore == nil || res.Restore.ResetDimension != "nether" {
		t.Fatalf("terrain reset: %+v", res)
	}
	for _, dir := range []string{"world/region", "world/DIM1/region"} {
		if _, err := os.Stat(filepath.Join(dst, dir, "r.0.0.mca")); err != nil {
			t.Fatal(err)
		}
	}
	for _, part := range []string{"region", "poi"} {
		if _, err := os.Stat(filepath.Join(dst, "world/DIM-1", part)); !os.IsNotExist(err) {
			t.Fatal("Nether terrain was retained")
		}
	}
	restore.Restore.ResetDimension = ""
	// The operator reads the result from the termination log, so a Job
	// that cannot write it fails, whatever the work did.
	opts := JobOptions{DataDir: t.TempDir(), Downloader: fetch.Downloader{Client: srv.Client()},
		RequestPath: filepath.Join(t.TempDir(), "request.json"), TerminationPath: filepath.Join(t.TempDir(), "missing", "termination-log")}
	data, _ := json.Marshal(restore)
	if err := os.WriteFile(opts.RequestPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := RunJob(t.Context(), opts); code == 0 {
		t.Error("exit code 0 without a result")
	}
	if _, err := os.Stat(filepath.Join(opts.DataDir, "world/level.dat")); err != nil {
		t.Errorf("the restore itself failed: %v", err)
	}

	// A killed restore left part of a world: a backup of it would later
	// restore as if it were complete.
	if err := os.WriteFile(filepath.Join(src, ".qumine/restoring"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s3 = fakes3.New(t)
	code, res = runJob(t, JobOptions{DataDir: src, UploadClient: s3.Client()}, agentv1.JobRequest{Backup: &agentv1.BackupRequest{
		ID: "job-2", Upload: agentv1.Upload{PartURLs: s3.PartURLs("https://s3.example", 10), PartSize: agentv1.MinPartSize, MaxBytes: 1 << 30}}})
	if code == 0 || res.Phase != agentv1.PhaseFailed || !strings.Contains(res.Message, ".qumine/restoring") || s3.PutCount() != 0 {
		t.Errorf("backup of an unfinished restore: code %d, %d parts, %+v", code, s3.PutCount(), res)
	}
}

func TestRequestNeedsOneOperation(t *testing.T) {
	for name, req := range map[string]agentv1.JobRequest{
		"empty": {},
		"both":  {Backup: &agentv1.BackupRequest{}, Restore: &agentv1.RestoreRequest{}},
	} {
		if code, res := runJob(t, JobOptions{DataDir: t.TempDir()}, req); code == 0 || res.Phase != agentv1.PhaseFailed || res.Message == "" {
			t.Errorf("%s: code %d %+v", name, code, res)
		}
	}
}

func TestEncodeResultFits(t *testing.T) {
	long := strings.Repeat("é", 5000)
	for name, res := range map[string]agentv1.JobResult{
		"message": {Phase: agentv1.PhaseFailed, Message: long},
		// A failed backup repeats the message in the operation.
		"backup": {Phase: agentv1.PhaseFailed, Message: long, Backup: &agentv1.BackupOperation{ID: "b", Phase: agentv1.PhaseFailed, Message: long}},
	} {
		data := EncodeResult(res)
		if len(data) > maxResultBytes {
			t.Fatalf("%s: %d bytes", name, len(data))
		}
		var back agentv1.JobResult
		if err := json.Unmarshal(data, &back); err != nil || back.Phase != agentv1.PhaseFailed {
			t.Fatalf("%s: %v %+v", name, err, back)
		}
		if len(back.Message) < maxResultBytes/2 || !strings.HasPrefix(back.Message, "éé") {
			t.Errorf("%s: message cut to %d bytes: %.20q", name, len(back.Message), back.Message)
		}
	}
}

func TestResetRejectsLinkedDimension(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "world/region"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".", filepath.Join(root, "world/DIM1")); err != nil {
		t.Fatal(err)
	}
	if err := resetTerrain(root, "end"); err == nil {
		t.Fatal("followed alias to overworld")
	}
	if _, err := os.Stat(filepath.Join(root, "world/region")); err != nil {
		t.Fatal(err)
	}
}
