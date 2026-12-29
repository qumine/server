package backup

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/archive"
	"github.com/qumine/server/console"
	"github.com/qumine/server/datadir"
)

type Console interface {
	// WaitForLine sends command and returns the first line match accepts;
	// sent reports whether the command was written.
	WaitForLine(ctx context.Context, command string, match func(line string) bool) (line string, sent bool, err error)
	Running() bool
}

// Console messages of the game and Paper (the server logs in en_us). Where
// several wordings mean the same, the second is from before 1.13 and the
// third from Paper 1.7.10, which never says that saving was off already.
const (
	msgWasOff     = "Saving is already turned off"
	msgUnknownCmd = "Unknown or incomplete command"
)

var (
	msgSaveOff    = []string{"Automatic saving is now disabled", "Turned off world auto-saving", "Disabled level saving", msgWasOff}
	msgSaveOn     = []string{"Automatic saving is now enabled", "Turned on world auto-saving", "Enabled level saving", "Saving is already turned on"}
	msgSaved      = []string{"Saved the game", "Saved the world", "Save complete"}
	msgSaveFailed = []string{"Unable to save the game", "Saving failed"}
)

const (
	DefaultLiveTimeout = 30 * time.Minute
	maxOperations      = 32
	saveTimeout        = 15 * time.Minute // bounds "save-all flush"
	quietWrites        = 3 * time.Second  // how long a queue counts as written
)

// errNoSaveAll: without save-all (Folia), a running server's world cannot
// be flushed for a consistent archive. The backup fails instead of answering
// 409, so a future Folia with save-all works unchanged.
var errNoSaveAll = errors.New("the server has no save-all command (Folia removed it), so a running server's world cannot be flushed to disk consistently; back up the stopped server's volume with a backup Job instead")

var (
	ErrConflict   = errors.New("another backup or save pause is running")
	ErrNotRunning = errors.New("the server is not running")
	ErrInvalid    = errors.New("invalid request")
)

// Manager runs backups of a live server and pauses of its saves, one at a
// time.
type Manager struct {
	LiveTimeout time.Duration       // Nonpositive uses DefaultLiveTimeout.
	OnSavePause func(time.Duration) // Live backups that owe save-on.
	DataDir     string
	Console     Console
	Client      *http.Client
	UserAgent   string
	Log         *slog.Logger
	OriginFile  string                     // read-only projection beside the agent token
	OnComplete  func(time.Duration, error) // one observation per live backup, outside the manager lock
	NoFlush     bool                       // the server must not get "save-all flush"

	mu        sync.Mutex
	closed    bool
	idleSince time.Time
	ops       map[string]*agentv1.BackupOperation
	order     []string
	pauses    map[string]*pause
	paused    []string // pause IDs, oldest first
	running   string   // the backup or pause holding the slot
	cancel    context.CancelFunc
	// archived is closed once the running backup no longer reads the data
	// directory or writes its upload; nil for a pause.
	archived chan struct{}
	done     chan struct{}
	// savingOff is the last unconfirmed save-on: saving may still be off
	// because of a backup or a pause.
	savingOff error
}

func (m *Manager) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.New(slog.DiscardHandler)
}

func validateID(id string) error {
	if id == "" || len(id) > 253 || strings.ContainsFunc(id, func(r rune) bool { return r <= 0x20 || r == 0x7f || r == '/' }) {
		return fmt.Errorf("%w: id must be 1-253 printable characters without spaces or slashes", ErrInvalid)
	}
	return nil
}

func validateRequest(req agentv1.BackupRequest, origin string) error {
	if err := validateID(req.ID); err != nil {
		return err
	}
	if err := validateUpload(req.Upload, origin); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return nil
}

// Start starts a backup, or returns the operation with the same ID. The
// backup outlives ctx; Shutdown ends it.
func (m *Manager) Start(ctx context.Context, req agentv1.BackupRequest) (agentv1.BackupOperation, error) {
	// Capture the trusted authority once. Rotation during a multipart
	// transfer must never send a later part to a different store.
	origin, err := m.liveOrigin(req.ID)
	if err != nil {
		return agentv1.BackupOperation{}, err
	}
	if err := validateRequest(req, origin); err != nil {
		return agentv1.BackupOperation{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ops == nil {
		m.ops = map[string]*agentv1.BackupOperation{}
	}
	if op, ok := m.ops[req.ID]; ok {
		return *op, nil
	}
	if m.running != "" {
		return agentv1.BackupOperation{}, fmt.Errorf("%w (%s)", ErrConflict, m.running)
	}
	if m.closed || m.Console == nil || !m.Console.Running() {
		return agentv1.BackupOperation{}, ErrNotRunning
	}
	// Nothing runs now, so the oldest operation is finished.
	if len(m.order) == maxOperations {
		delete(m.ops, m.order[0])
		m.order = m.order[1:]
	}
	op := &agentv1.BackupOperation{ID: req.ID, Phase: agentv1.PhaseRunning}
	m.ops[req.ID] = op
	m.order = append(m.order, req.ID)
	timeout := m.LiveTimeout
	if timeout <= 0 {
		timeout = DefaultLiveTimeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	m.running, m.cancel, m.archived, m.done = req.ID, cancel, make(chan struct{}), make(chan struct{})
	go m.run(ctx, cancel, origin, req, m.archived, m.done)
	return *op, nil
}

func (m *Manager) Get(id string) (agentv1.BackupOperation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	op, ok := m.ops[id]
	if !ok {
		return agentv1.BackupOperation{}, false
	}
	return *op, true
}

func (m *Manager) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running != ""
}

// CloseIfIdleSince atomically refuses new work only if no backup or save
// pause overlapped the given window and saving was confirmed.
func (m *Manager) CloseIfIdleSince(since time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.running != "" || m.savingOff != nil || m.idleSince.After(since) {
		return false
	}
	m.closed = true
	return true
}

// Close refuses new backups and pauses.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
}

// Shutdown refuses new backups and pauses, cancels a running one, waits
// until a backup stopped archiving, and waits, bounded by ctx, until it
// turned saving back on. An error means saving may still be off.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	cancel, archived, done := m.cancel, m.archived, m.done
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		if archived != nil {
			<-archived
		}
		select {
		case <-done:
		case <-ctx.Done():
			return fmt.Errorf("the running backup or save pause did not turn saving back on in time: %w", ctx.Err())
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.savingOff
}

func (m *Manager) run(ctx context.Context, cancel context.CancelFunc, origin string, req agentv1.BackupRequest, archived, done chan struct{}) {
	defer cancel()
	log := m.log().With("backup", req.ID)
	start := time.Now()
	res, err := m.live(ctx, origin, req, archived, log)
	elapsed := time.Since(start)
	if m.OnComplete != nil {
		m.OnComplete(elapsed, err)
	}
	log = log.With("durationSeconds", elapsed.Seconds())
	m.mu.Lock()
	op := m.ops[req.ID]
	op.SizeBytes, op.Parts = res.SizeBytes, res.Parts
	if err != nil {
		op.Phase, op.Message = agentv1.PhaseFailed, err.Error()
		log.Error("backup failed", "err", err)
	} else {
		op.Phase, op.SHA256 = agentv1.PhaseSucceeded, res.SHA256
		op.Message = fmt.Sprintf("uploaded %d bytes in %d parts in %s", res.SizeBytes, res.Parts, time.Since(start).Round(time.Second))
		log.Info("backup succeeded", "bytes", res.SizeBytes, "parts", res.Parts)
	}
	m.running, m.cancel, m.archived, m.done = "", nil, nil, nil
	m.idleSince = time.Now()
	m.mu.Unlock()
	close(done)
}

// live archives between save-off + save-all flush and save-on. Saving is
// turned back on whatever happens, unless someone else turned it off
// before the backup. A save-on the server did not confirm fails the backup.
// archived is closed before save-on.
func (m *Manager) live(ctx context.Context, origin string, req agentv1.BackupRequest, archived chan struct{}, log *slog.Logger) (agentv1.BackupOperation, error) {
	if datadir.Exists(filepath.Join(m.DataDir, datadir.Restoring)) {
		close(archived)
		return agentv1.BackupOperation{}, errUnfinishedRestore
	}
	start := time.Now()
	players := &playerFiles{dir: m.DataDir, log: log}
	if req.Upload.PartSize > maxMemoryPart {
		players.part = req.Upload.PartSize
	}
	defer players.close()
	owed, err := m.saveOffAndFlush(ctx, log, players)
	var result agentv1.BackupOperation
	if err == nil {
		log.Info("world saved, archiving")
		result, err = m.archive(ctx, origin, req, players.frozen, log)
	}
	close(archived)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if err == nil {
			err = ctx.Err()
		}
		err = fmt.Errorf("live backup timed out: %w", err)
	}
	if owed {
		resumeErr := m.saveOn(ctx)
		elapsed := time.Since(start)
		if resumeErr != nil {
			log.Warn("save-on was not confirmed, check automatic saving immediately", "pauseSeconds", elapsed.Seconds(), "err", resumeErr)
			err = errors.Join(err, resumeErr)
		}
		if m.OnSavePause != nil {
			m.OnSavePause(elapsed)
		}
	}
	return result, err
}

// saveOffAndFlush runs save-off, then save-all flush. owed reports that
// saving must be turned back on, also after an error: unless the server
// answered that saving was off before, which was someone's choice. Unless
// players is nil, it reads the players' files that belong to the save.
func (m *Manager) saveOffAndFlush(ctx context.Context, log *slog.Logger, players *playerFiles) (owed bool, err error) {
	ackCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	line, sent, err := m.Console.WaitForLine(ackCtx, "save-off", console.Answer(msgSaveOff...))
	cancel()
	if err != nil {
		// The server may have turned saving off without its answer
		// arriving in time.
		return sent, fmt.Errorf("save-off: %w", err)
	}
	m.mu.Lock()
	ours := m.savingOff != nil
	m.mu.Unlock()
	owed = !console.Answer(msgWasOff)(line) || ours
	if !owed {
		log.Info("saving was already off; leaving it off after the backup or pause")
	}
	saveCtx, cancel := context.WithTimeout(ctx, saveTimeout)
	defer cancel()
	save := "save-all flush"
	if m.NoFlush {
		save = "save-all"
	}
	for again := true; again; {
		if err := players.expect(saveCtx); err != nil {
			return owed, err
		}
		line, _, err = m.Console.WaitForLine(saveCtx, save, console.Answer(slices.Concat(msgSaved, msgSaveFailed, []string{msgUnknownCmd})...))
		if err != nil {
			return owed, fmt.Errorf("%s: %w", save, err)
		}
		switch {
		case console.Answer(msgUnknownCmd)(line):
			return owed, errNoSaveAll
		case console.Answer(msgSaveFailed...)(line):
			return owed, fmt.Errorf("%s: %s", save, console.Message(line))
		}
		// Before the wait below, in which players can leave.
		if again, err = players.read(saveCtx); err != nil {
			return owed, err
		}
	}
	if m.NoFlush {
		if err := waitForWrites(saveCtx, m.DataDir); err != nil {
			return owed, fmt.Errorf("%s: %w", save, err)
		}
	}
	return owed, nil
}

// waitForWrites returns once no region file changed for quietWrites. Without
// a flush, save-all answers when the chunks are queued, and a thread then
// writes one every 10 ms.
func waitForWrites(ctx context.Context, dir string) error {
	type stamp struct {
		size int64
		at   time.Time
	}
	regions := func() (map[string]stamp, error) {
		out := map[string]stamp{}
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			switch {
			case errors.Is(err, fs.ErrNotExist): // removed during the walk
				return nil
			case err != nil:
				return err
			case d.IsDir() && slices.Contains([]string{"cache", "logs", "plugins"}, d.Name()) && filepath.Dir(p) == filepath.Clean(dir):
				return fs.SkipDir
			case !d.Type().IsRegular() || filepath.Ext(p) != ".mca":
				return nil
			}
			info, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			out[p] = stamp{info.Size(), info.ModTime()}
			return nil
		})
		return out, err
	}
	last, err := regions()
	if err != nil {
		return err
	}
	for quiet := time.Now(); time.Since(quiet) < quietWrites; {
		select {
		case <-ctx.Done():
			return fmt.Errorf("the server is still writing the world: %w", ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
		now, err := regions()
		if err != nil {
			return err
		}
		if !maps.Equal(now, last) {
			last, quiet = now, time.Now()
		}
	}
	return nil
}

// pause is a pause of the server's saves. It holds the Manager's slot from
// save-off until saving is back as it was.
type pause struct {
	id  string
	end context.CancelFunc // Resume ends the pause, also during its flush
	// flushed is closed once the world is flushed, or the pause failed.
	flushed    chan struct{}
	err        error
	alreadyOff bool
	// ended is set under the Manager's mu once the pause no longer holds
	// saving off, before save-on is sent; expired unless its resume ended it
	// after the flush.
	ended, expired bool
	// failed is set under mu when the flush failed before a resume, the
	// deadline or a shutdown ended the pause. Until a resume arrives, a
	// repeat answers the flush's error instead of 409.
	failed bool
	// done is closed once saving is back as it was and the slot is free.
	done chan struct{}
}

// Pause turns saving off and flushes the world, and returns once it did.
// The same ID again waits for that pause and keeps its deadline.
func (m *Manager) Pause(ctx context.Context, req agentv1.PauseRequest) (agentv1.PauseResponse, error) {
	if err := validateID(req.ID); err != nil {
		return agentv1.PauseResponse{}, err
	}
	p, err := m.startPause(ctx, req)
	if err != nil {
		return agentv1.PauseResponse{}, err
	}
	select {
	case <-p.flushed:
	case <-ctx.Done():
		return agentv1.PauseResponse{}, ctx.Err()
	}
	if p.err != nil {
		return agentv1.PauseResponse{}, p.err
	}
	m.mu.Lock()
	ended := p.ended
	m.mu.Unlock()
	if ended {
		return agentv1.PauseResponse{}, fmt.Errorf("%w: the save pause %s ended", ErrConflict, p.id)
	}
	return agentv1.PauseResponse{AlreadyOff: p.alreadyOff}, nil
}

func (m *Manager) startPause(ctx context.Context, req agentv1.PauseRequest) (*pause, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.pauses[req.ID]; ok && p.ended && !p.failed {
		return nil, fmt.Errorf("%w: the save pause %s ended", ErrConflict, p.id)
	} else if ok {
		return p, nil
	}
	if req.MaxSeconds < 1 || req.MaxSeconds > agentv1.MaxPauseSeconds {
		return nil, fmt.Errorf("%w: maxSeconds must be from 1 to %d", ErrInvalid, agentv1.MaxPauseSeconds)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.running != "" {
		return nil, fmt.Errorf("%w (%s)", ErrConflict, m.running)
	}
	if m.closed || m.Console == nil || !m.Console.Running() {
		return nil, ErrNotRunning
	}
	if m.pauses == nil {
		m.pauses = map[string]*pause{}
	}
	// Nothing runs now, so the oldest pause ended.
	if len(m.paused) == maxOperations {
		delete(m.pauses, m.paused[0])
		m.paused = m.paused[1:]
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(req.MaxSeconds)*time.Second)
	p := &pause{id: req.ID, end: cancel, flushed: make(chan struct{}), done: make(chan struct{})}
	m.pauses[req.ID] = p
	m.paused = append(m.paused, req.ID)
	m.running, m.cancel, m.done = req.ID, cancel, p.done
	go m.runPause(ctx, cancel, p)
	return p, nil
}

// runPause ends p when ctx ends (at Resume, its deadline or a shutdown),
// also during its flush, or once its flush failed, and then turns saving
// back on until the server confirms it or the Manager shuts down.
func (m *Manager) runPause(ctx context.Context, cancel context.CancelFunc, p *pause) {
	defer cancel()
	log := m.log().With("pause", p.id)
	owed, err := m.saveOffAndFlush(ctx, log, nil)
	p.err, p.alreadyOff = err, !owed
	if err != nil {
		// Also when a resume cut the flush short: the pause never held.
		m.mu.Lock()
		p.ended, p.expired, p.failed = true, true, ctx.Err() == nil
		m.mu.Unlock()
	}
	close(p.flushed)
	if err != nil {
		log.Error("pausing saves failed", "err", err)
	} else {
		log.Info("saves paused")
		<-ctx.Done()
	}
	m.mu.Lock()
	if !p.ended {
		p.ended, p.expired = true, true
	}
	expired := p.expired
	m.mu.Unlock()
	if owed && expired && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		log.Warn("the pause reached its deadline, resuming saves")
	}
	for owed {
		err := m.saveOn(ctx)
		m.mu.Lock()
		closed := m.closed
		m.mu.Unlock()
		if err == nil || closed {
			break
		}
		log.Warn("save-on was not confirmed, trying again", "err", err)
	}
	m.mu.Lock()
	m.running, m.cancel, m.done = "", nil, nil
	m.idleSince = time.Now()
	m.mu.Unlock()
	close(p.done)
}

// Resume ends the pause with id and returns once saving is back as it was.
// The answer is expired unless the pause still held when it was first
// resumed. An ID the Manager does not know (after a restart, say) is
// answered as expired and touches nothing.
func (m *Manager) Resume(ctx context.Context, id string) (agentv1.ResumeResponse, error) {
	m.mu.Lock()
	p, ok := m.pauses[id]
	if ok {
		p.failed = false
	}
	if ok && !p.ended {
		p.ended = true
		p.end()
	}
	m.mu.Unlock()
	if !ok {
		return agentv1.ResumeResponse{Expired: true}, nil
	}
	select {
	case <-p.done:
	case <-ctx.Done():
		return agentv1.ResumeResponse{}, ctx.Err()
	}
	return agentv1.ResumeResponse{Expired: p.expired}, nil
}

// saveOn records whether saving may still be off because of a backup or a
// save pause.
func (m *Manager) saveOn(ctx context.Context) error {
	err := confirmSaveOn(ctx, m.Console)
	m.mu.Lock()
	m.savingOff = err
	m.mu.Unlock()
	return err
}

// confirmSaveOn runs even when ctx was cancelled for a shutdown. The
// command is idempotent, so it is repeated until the server confirms it or
// a minute is up; each attempt waits a sixth of that for its answer. A
// server that exited has nothing left to save.
func confirmSaveOn(ctx context.Context, con Console) error {
	const budget = time.Minute
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	for {
		attempt, cancelAttempt := context.WithTimeout(ctx, budget/6)
		_, _, err := con.WaitForLine(attempt, "save-on", console.Answer(msgSaveOn...))
		cancelAttempt()
		if err == nil || errors.Is(err, console.ErrNotRunning) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("save-on was not confirmed, so the server may not save the world until saving is turned on: %w", err)
		case <-time.After(time.Second):
		}
	}
}

func (m *Manager) archive(ctx context.Context, origin string, req agentv1.BackupRequest, players *archive.Frozen, log *slog.Logger) (agentv1.BackupOperation, error) {
	return archiveAndUpload(ctx, m.DataDir, m.Client, m.UserAgent, origin, req, players, log, func(size int64, parts int) {
		m.mu.Lock()
		defer m.mu.Unlock()
		op := m.ops[req.ID]
		op.SizeBytes, op.Parts = size, parts
	})
}

// errUnfinishedRestore: a backup of a partial restore would later restore
// as if it were complete.
var errUnfinishedRestore = errors.New("refusing to back up a data directory that holds an unfinished restore (" + datadir.Restoring + "), since its data may be partial; restore it again first")

// ArchiveAndUpload archives dataDir as .tar.zst into the request's upload.
func ArchiveAndUpload(ctx context.Context, dataDir string, client *http.Client, userAgent string, req agentv1.BackupRequest, log *slog.Logger, progress func(int64, int)) (agentv1.BackupOperation, error) {
	// The one-shot Job reads a trusted, locally mounted request. With no
	// explicit pin it still requires public HTTPS and checks every dial.
	origin := os.Getenv("QUMINE_BACKUP_ORIGIN")
	if origin == "" && len(req.Upload.PartURLs) > 0 {
		dest, err := uploadDestination(req.Upload.PartURLs[0], "")
		if err != nil {
			return agentv1.BackupOperation{}, err
		}
		origin = dest.Scheme + "://" + dest.Host
		if client == nil {
			client = publicUploadClient()
		}
	}
	return archiveAndUpload(ctx, dataDir, client, userAgent, origin, req, nil, log, progress)
}

func archiveAndUpload(ctx context.Context, dataDir string, client *http.Client, userAgent, origin string, req agentv1.BackupRequest, players *archive.Frozen, log *slog.Logger, progress func(int64, int)) (agentv1.BackupOperation, error) {
	op := agentv1.BackupOperation{ID: req.ID, Phase: agentv1.PhaseRunning}
	if err := datadir.CheckStateDir(dataDir); err != nil {
		return op, err
	}
	if datadir.Exists(filepath.Join(dataDir, datadir.Restoring)) {
		return op, errUnfinishedRestore
	}
	up, err := newUploader(ctx, client, origin, req.Upload, datadir.TmpDir(dataDir), progress)
	if err != nil {
		return op, err
	}
	up.userAgent = userAgent
	if err := archive.CreateFrozen(ctx, dataDir, up, log, players); err != nil {
		up.Abort()
		op.SizeBytes, op.Parts = up.uploaded, up.parts
		return op, err
	}
	if err := up.Close(); err != nil {
		op.SizeBytes, op.Parts = up.uploaded, up.parts
		return op, err
	}
	op.Phase = agentv1.PhaseSucceeded
	op.SizeBytes, op.Parts, op.SHA256 = up.total, up.parts, hex.EncodeToString(up.sha.Sum(nil))
	return op, nil
}
