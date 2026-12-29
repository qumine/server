// Package httpapi serves the agent HTTP API (api/agent/v1).
package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/backup"
	"github.com/qumine/server/console"
	"github.com/qumine/server/datadir"
)

type Agent interface {
	Status() agentv1.Status
	Ready() bool
	// Running reports whether the server runs and is not stopping.
	Running() bool
}

// Console is the server's console; nil without a server.
type Console interface {
	Command(line string) error
}

// Backups is only available when the game supports saving through
// the console.
type Backups interface {
	Start(context.Context, agentv1.BackupRequest) (agentv1.BackupOperation, error)
	Get(id string) (agentv1.BackupOperation, bool)
	Pause(context.Context, agentv1.PauseRequest) (agentv1.PauseResponse, error)
	Resume(ctx context.Context, id string) (agentv1.ResumeResponse, error)
}

type Server struct {
	Token   *TokenSource
	Data    *datadir.Dir
	Agent   Agent
	Console Console
	// Refuses says why a command may not come from outside, or is nil.
	Refuses func(command string) error
	Logs    *console.Buffer
	Backups Backups
	Log     *slog.Logger

	// archiving holds the one folder download at a time.
	archiving atomic.Bool
	// beforeUpdate, when set, runs in PUT after the body is written and
	// before the volume's write lock is taken (tests).
	beforeUpdate func()
}

func (s *Server) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+agentv1.PathHealthz, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET "+agentv1.PathReadyz, func(w http.ResponseWriter, _ *http.Request) {
		if s.Agent.Ready() {
			_, _ = io.WriteString(w, "ok\n")
			return
		}
		http.Error(w, "not ready", http.StatusServiceUnavailable)
	})
	mux.Handle("GET "+agentv1.PathStatus, s.auth(s.status))
	mux.Handle("POST "+agentv1.PathConsole, s.auth(s.console))
	mux.Handle("GET "+agentv1.PathLogs, s.auth(s.logs))
	mux.Handle("POST "+agentv1.PathBackups, s.auth(s.startBackup))
	mux.Handle("GET "+agentv1.PathBackups+"/{id}", s.auth(s.getBackup))
	mux.Handle("POST "+agentv1.PathPause, s.auth(s.pause))
	mux.Handle("POST "+agentv1.PathResume, s.auth(s.resume))
	mux.Handle("GET "+agentv1.PathFiles+"{path...}", s.auth(s.getFile))
	mux.Handle("PUT "+agentv1.PathFiles+"{path...}", s.auth(s.putFile))
	mux.Handle("DELETE "+agentv1.PathFiles+"{path...}", s.auth(s.deleteFile))
	mux.Handle("POST "+agentv1.PathFiles+"{path...}", s.auth(s.postFile))
	return s.guard(mux)
}

// guard rejects invalid file paths, also a rename's destination, before
// ServeMux can normalize them into redirects.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// net/http may drain a body even if the handler rejects it unread.
		// Bodyless log subscriptions must not inherit a read deadline.
		if r.Body != nil && r.Body != http.NoBody {
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Now().Add(streamTimeout))
			r.Body = requestBody{r.Body, rc}
		}
		if rest, ok := strings.CutPrefix(r.URL.Path, agentv1.PathFiles); ok {
			_, err := cleanFilePath(rest)
			if err == nil {
				_, err = cleanFilePath(r.URL.Query().Get("to"))
			}
			if err != nil {
				if !s.Token.Valid(r) {
					unauthorized(w)
					return
				}
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) auth(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.Token.Valid(r) {
			unauthorized(w)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		h(w, r)
	})
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="qumine-agent"`)
	writeError(w, http.StatusUnauthorized, "missing or invalid bearer token")
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(agentv1.Error{Message: msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) status(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.Agent.Status())
}

func validateCommand(cmd string) error {
	switch {
	case strings.TrimSpace(cmd) == "":
		return errors.New("command is empty")
	case len([]rune(cmd)) > 1024:
		return errors.New("command is longer than 1024 characters")
	case strings.ContainsFunc(cmd, func(r rune) bool { return r < 0x20 || (r >= 0x7f && r < 0xa0) || r == '\u2028' || r == '\u2029' }):
		return errors.New("command contains control characters")
	case strings.HasPrefix(cmd, "/"):
		return errors.New(`command must not start with "/"`)
	}
	return nil
}

func (s *Server) console(w http.ResponseWriter, r *http.Request) {
	var req agentv1.ConsoleRequest
	if err := decodeJSON(w, r, &req, 8<<10); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateCommand(req.Command); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.Refuses != nil {
		if err := s.Refuses(req.Command); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if s.Console == nil || !s.Agent.Running() {
		writeError(w, http.StatusConflict, "the server is not running")
		return
	}
	if err := s.Console.Command(req.Command); err != nil {
		if errors.Is(err, console.ErrNotRunning) {
			writeError(w, http.StatusConflict, "the server is not running")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log().Info("console command submitted")
	w.WriteHeader(http.StatusNoContent)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("invalid JSON body: expected a single JSON value within the size limit")
	}
	return nil
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	tail := 200
	if v := r.URL.Query().Get("tail"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "tail must be a non-negative number")
			return
		}
		tail = min(n, 5000)
	}
	follow := false
	if v := r.URL.Query().Get("follow"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "follow must be true or false")
			return
		}
		follow = b
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if s.Logs == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	w = streamWriter{w, http.NewResponseController(w)}
	if follow {
		// The client is gone when a write fails, so there is no one to tell.
		_ = s.followLogs(r.Context(), w, tail)
		return
	}
	bw := bufio.NewWriter(w)
	for _, l := range s.Logs.Tail(tail) {
		if _, err := bw.WriteString(l); err != nil {
			return
		}
		if err := bw.WriteByte('\n'); err != nil {
			return
		}
	}
	_ = bw.Flush()
}

// followLogs writes the last lines and then new ones until the client leaves
// or the server's output ends.
func (s *Server) followLogs(ctx context.Context, w http.ResponseWriter, tail int) error {
	lines, sub := s.Logs.Subscribe(tail, 4096)
	defer sub.Close()
	rc := http.NewResponseController(w)
	w.WriteHeader(http.StatusOK)
	for _, l := range lines {
		if _, err := io.WriteString(w, l+"\n"); err != nil {
			return err
		}
	}
	for {
		// Everything queued was written: flush, then wait for more.
		if err := rc.Flush(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case l, ok := <-sub.C:
			if !ok {
				return nil
			}
			if err := writeQueued(w, l, sub.C); err != nil {
				return err
			}
		}
	}
}

// writeQueued writes line and whatever else is queued already.
func writeQueued(w io.Writer, line string, queue <-chan string) error {
	for {
		if _, err := io.WriteString(w, line+"\n"); err != nil {
			return err
		}
		select {
		case next, ok := <-queue:
			if !ok {
				return nil
			}
			line = next
		default:
			return nil
		}
	}
}

func (s *Server) startBackup(w http.ResponseWriter, r *http.Request) {
	var req agentv1.BackupRequest
	if err := decodeJSON(w, r, &req, 16<<20); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.Backups == nil {
		writeError(w, http.StatusConflict, "live backups and save pauses are unavailable for this server")
		return
	}
	op, err := s.Backups.Start(r.Context(), req)
	if err != nil {
		backupError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, op)
}

func backupError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, backup.ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, backup.ErrConflict), errors.Is(err, backup.ErrNotRunning):
		status = http.StatusConflict
	}
	writeError(w, status, err.Error())
}

func (s *Server) getBackup(w http.ResponseWriter, r *http.Request) {
	if s.Backups == nil {
		writeError(w, http.StatusNotFound, "unknown backup")
		return
	}
	op, ok := s.Backups.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "unknown backup")
		return
	}
	writeJSON(w, http.StatusOK, op)
}

func (s *Server) pause(w http.ResponseWriter, r *http.Request) {
	var req agentv1.PauseRequest
	if err := decodeJSON(w, r, &req, 8<<10); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.Backups == nil {
		writeError(w, http.StatusConflict, "live backups and save pauses are unavailable for this server")
		return
	}
	res, err := s.Backups.Pause(r.Context(), req)
	if err != nil {
		backupError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) resume(w http.ResponseWriter, r *http.Request) {
	var req agentv1.ResumeRequest
	if err := decodeJSON(w, r, &req, 8<<10); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Without a server, the agent knows no pause.
	res := agentv1.ResumeResponse{Expired: true}
	if s.Backups != nil {
		var err error
		if res, err = s.Backups.Resume(r.Context(), req.ID); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, res)
}
