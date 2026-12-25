package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/datadir"
	"github.com/qumine/server/fetch"
)

type JobOptions struct {
	RequestPath     string
	DataDir         string
	TerminationPath string
	Log             *slog.Logger
	Downloader      fetch.Downloader
	UploadClient    *http.Client
	UserAgent       string
}

// maxResultBytes is what Kubernetes reads from the termination log.
const maxResultBytes = 4096

// RunJob runs "qumine-agent job": a backup of a stopped data directory or
// a restore into an empty one. It writes the JobResult and returns the
// exit code.
func RunJob(ctx context.Context, opts JobOptions) int {
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	start := time.Now()
	operation, res := run(ctx, opts, log)
	log = log.With("operation", operation, "durationSeconds", time.Since(start).Seconds())
	data := EncodeResult(res)
	fmt.Fprintln(os.Stdout, string(data))
	// Without the result the operator cannot use the work: fail the Job.
	if err := os.WriteFile(opts.TerminationPath, data, 0o644); err != nil {
		log.Error("writing the job result", "path", opts.TerminationPath, "err", err)
		return 1
	}
	if res.Phase != agentv1.PhaseSucceeded {
		log.Error("job failed", "message", res.Message)
		return 1
	}
	log.Info("job succeeded", "message", res.Message)
	return 0
}

// EncodeResult fits a result into maxResultBytes: a failed backup's copy
// of the message goes first, then the message is shortened.
func EncodeResult(res agentv1.JobResult) []byte {
	data, _ := json.Marshal(res)
	if len(data) > maxResultBytes && res.Backup != nil && res.Backup.Message != "" {
		op := *res.Backup
		op.Message = ""
		res.Backup = &op
		data, _ = json.Marshal(res)
	}
	if len(data) > maxResultBytes && res.Message != "" {
		// Escaping makes the encoded size of a cut unpredictable: search for
		// the longest one that fits.
		message := res.Message
		encode := func(n int) []byte {
			res.Message = strings.ToValidUTF8(message[:n], "") + "…"
			data, _ := json.Marshal(res)
			return data
		}
		n := sort.Search(min(len(message), maxResultBytes), func(n int) bool { return len(encode(n+1)) > maxResultBytes })
		data = encode(n)
	}
	return data
}

func failed(err error) agentv1.JobResult {
	return agentv1.JobResult{Phase: agentv1.PhaseFailed, Message: err.Error()}
}

func run(ctx context.Context, opts JobOptions, log *slog.Logger) (string, agentv1.JobResult) {
	data, err := os.ReadFile(opts.RequestPath)
	if err != nil {
		return "invalid", failed(fmt.Errorf("reading job request: %w", err))
	}
	var req agentv1.JobRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return "invalid", failed(fmt.Errorf("parsing job request: %w", err))
	}
	switch {
	case req.Backup != nil && req.Restore == nil:
		return "backup", runBackup(ctx, opts, *req.Backup, log)
	case req.Restore != nil && req.Backup == nil:
		return "restore", runRestore(ctx, opts, *req.Restore, log)
	default:
		return "invalid", failed(errors.New("job request must set exactly one of backup or restore"))
	}
}

func runBackup(ctx context.Context, opts JobOptions, req agentv1.BackupRequest, log *slog.Logger) agentv1.JobResult {
	if err := validateRequest(req, os.Getenv("QUMINE_BACKUP_ORIGIN")); err != nil {
		return failed(err)
	}
	log.Info("archiving the stopped data directory", "backup", req.ID)
	op, err := ArchiveAndUpload(ctx, opts.DataDir, opts.UploadClient, opts.UserAgent, req, log, func(size int64, parts int) {
		log.Debug("uploaded part", "parts", parts, "bytes", size)
	})
	if err != nil {
		op.Phase, op.Message = agentv1.PhaseFailed, err.Error()
		return agentv1.JobResult{Phase: agentv1.PhaseFailed, Message: err.Error(), Backup: &op}
	}
	return agentv1.JobResult{Phase: agentv1.PhaseSucceeded,
		Message: fmt.Sprintf("uploaded %d bytes in %d parts", op.SizeBytes, op.Parts), Backup: &op}
}

func runRestore(ctx context.Context, opts JobOptions, req agentv1.RestoreRequest, log *slog.Logger) agentv1.JobResult {
	opts.Downloader.UserAgent = opts.UserAgent
	d, err := datadir.Open(opts.DataDir)
	if err != nil {
		return failed(err)
	}
	defer d.Close()
	res, err := Restore(ctx, d, req, &opts.Downloader, log)
	if err != nil {
		return failed(err)
	}
	return agentv1.JobResult{Phase: agentv1.PhaseSucceeded,
		Message: fmt.Sprintf("restored world with data version %d", res.World.DataVersion), Restore: &res}
}
