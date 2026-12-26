package v1

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// TestWire pins the bytes of the HTTP bodies and Job files. Digest-pinned
// runtime images keep running across operator upgrades, so every operator
// must speak what they speak.
func TestWire(t *testing.T) {
	started := time.Date(2026, 12, 9, 10, 30, 0, 0, time.UTC)
	sampled := time.Date(2026, 12, 9, 11, 0, 10, 0, time.UTC)
	succeeded := BackupOperation{ID: "6f1c2b9e-3a4d-4e5f-8a7b-9c0d1e2f3a4b", Phase: PhaseSucceeded, SizeBytes: 734003200, Parts: 2,
		SHA256: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"}
	backup := BackupRequest{ID: "6f1c2b9e-3a4d-4e5f-8a7b-9c0d1e2f3a4b", Upload: Upload{
		PartURLs: []string{"https://bucket.example.com/staging?partNumber=1&uploadId=u", "https://bucket.example.com/staging?partNumber=2&uploadId=u"},
		PartSize: 512 << 20, MaxBytes: 10 << 30,
	}}
	for _, tc := range []struct {
		file  string
		value any
	}{
		{"error.json", Error{Message: "the server is not running"}},
		{"status-running.json", Status{State: StateRunning, Players: Players{Online: 3, Max: 20}, DataUsedBytes: 1 << 30, StartedAt: started}},
		{"status-stopped.json", Status{State: StateStopped}},
		{"status-running-full.json", Status{State: StateRunning, Players: Players{Online: 3, Max: 20}, DataUsedBytes: 1 << 30, StartedAt: started,
			Ticks:  &Ticks{At: sampled, TPS: 19.9, MSPT: new(8.5)},
			Roster: &Roster{Names: []string{"Alex", "Sam", "Robin"}, Complete: true},
			Resources: &Resources{At: sampled, Session: "8d0f6c2a4b1e4f3a", CPUUsageMicros: 123456789012, CPUMillis: 1250,
				CPULimitMillis: 2000, MemoryBytes: 3 << 30, MemoryLimitBytes: 4 << 30,
				Heap: &Heap{UsedBytes: 1536 << 20, MaxBytes: 3 << 30, At: sampled}},
			Access: &AccessReport{Generation: 7,
				OperatorsAdded:   []AccessOperator{{UUID: "069a79f4-44e9-4726-a5be-fca90e38aaf5", Name: "Notch", Level: 2, BypassesPlayerLimit: true}},
				OperatorsRemoved: []AccessPlayer{{UUID: "853c80ef-3c37-49fd-aa49-938b674adae6", Name: "jeb_"}},
				PlayersAdded:     []AccessPlayer{{UUID: "00000000-0000-0000-0009-01f2b3c4d5e6", Name: ".BedrockPlayer"}},
				PlayersRemoved:   []AccessPlayer{{UUID: "61699b2e-d327-4a01-9f1e-0ea8c3f06bc6", Name: "Dinnerbone"}},
				AllowlistEnabled: new(false), MoreAdded: 3, Invalid: 1}}},
		// Right after the process started: one reading, no heap yet, no
		// limits (cgroup "max").
		{"status-starting-resources.json", Status{State: StateStarting, StartedAt: started,
			Resources: &Resources{At: sampled, Session: "8d0f6c2a4b1e4f3a", CPUUsageMicros: 2500000, MemoryBytes: 512 << 20},
			Access:    &AccessReport{Generation: 7, Error: "reading ops.json: unexpected end of JSON input"}}},
		{"status-bedrock.json", Status{State: StateRunning, Players: Players{Online: 1, Max: 20}, StartedAt: started,
			Roster: &Roster{Names: []string{"Good Player"}, Complete: true, XUIDs: map[string]string{"Good Player": "2535400000000001"}},
			BedrockAccess: &BedrockAccessReport{Generation: 7, Operators: []BedrockPlayer{{XUID: "2535400000000001", Name: "Good Player"}},
				Allowlist: []BedrockPlayer{{XUID: "2535400000000001", Name: "Good Player"}, {Name: "Sam"}}, More: 2, Error: "permissions.json: unexpected end of JSON input"}}},
		{"files.json", []FileInfo{
			{Name: "world", ModTime: started, Dir: true},
			{Name: "server.properties", Size: 1234, ModTime: started},
			{Name: "plugins", ModTime: started, Dir: true, Symlink: true},
		}},
		{"console-request.json", ConsoleRequest{Command: "say hello"}},
		{"backup-request.json", backup},
		{"backup-operation-running.json", BackupOperation{ID: "6f1c2b9e-3a4d-4e5f-8a7b-9c0d1e2f3a4b", Phase: PhaseRunning}},
		{"backup-operation-succeeded.json", succeeded},
		{"backup-operation-failed.json", BackupOperation{ID: "6f1c2b9e-3a4d-4e5f-8a7b-9c0d1e2f3a4b", Phase: PhaseFailed,
			Message: "the archive exceeds maxBytes", SizeBytes: 10 << 30, Parts: 20}},
		{"pause-request.json", PauseRequest{ID: "6f1c2b9e-3a4d-4e5f-8a7b-9c0d1e2f3a4b", MaxSeconds: 360}},
		{"pause-response.json", PauseResponse{}},
		{"resume-request.json", ResumeRequest{ID: "6f1c2b9e-3a4d-4e5f-8a7b-9c0d1e2f3a4b"}},
		{"resume-response.json", ResumeResponse{Expired: true}},
		{"job-request-backup.json", JobRequest{Backup: &backup}},
		{"job-request-restore.json", JobRequest{Restore: &RestoreRequest{URL: "https://bucket.example.com/backup?X-Amz-Signature=abc",
			Checksum: "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", MaxBytes: 10 << 30}}},
		{"job-result-backup.json", JobResult{Phase: PhaseSucceeded, Backup: &succeeded}},
		{"job-result-restore.json", JobResult{Phase: PhaseSucceeded, Restore: &RestoreResult{World: WorldInfo{DataVersion: 4189, SoftwareType: "Paper"}}}},
		{"job-result-failed.json", JobResult{Phase: PhaseFailed, Message: "checksum mismatch"}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			fixture, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			var want bytes.Buffer
			if err := json.Compact(&want, fixture); err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(tc.value)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want.Bytes()) {
				t.Errorf("the encoding changed:\n got %s\nwant %s", got, want.Bytes())
			}
			decoded := reflect.New(reflect.TypeOf(tc.value))
			if err := json.Unmarshal(fixture, decoded.Interface()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded.Elem().Interface(), tc.value) {
				t.Errorf("the decoding changed: %+v", decoded.Elem().Interface())
			}
		})
	}
}
