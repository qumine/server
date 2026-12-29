package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"syscall"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/backup"
	"github.com/qumine/server/console"
	"github.com/qumine/server/modpack"
)

// supervisor waits for the started server and stops it on request.
type supervisor struct {
	opts    Options
	state   *state
	console *console.Console
	logs    *console.Buffer
	backups *backup.Manager
	apiDone <-chan error
	// unresponsive receives when the server last answered a ping.
	unresponsive <-chan time.Time
	software     modpack.Software
}

// wait returns the server's exit code. The first stop can wait up to a
// minute for a backup, so it runs in wg and later signals still escalate.
// Without its API the server cannot be managed, so it is stopped like at a
// signal.
func (s *supervisor) wait(ctx context.Context, wg *sync.WaitGroup) (int, error) {
	log := s.opts.Log
	signals := 0
	stopping := false
	var apiErr error
	done, api := ctx.Done(), s.apiDone
	for {
		select {
		case <-s.console.Done():
			return s.exited(ctx, stopping, apiErr)
		case since := <-s.unresponsive:
			if stopping || !s.backups.CloseIfIdleSince(since) {
				continue
			}
			log.Warn("server unresponsive, requesting graceful shutdown", "timeout", s.opts.UnresponsiveTimeout)
		case <-done:
			done = nil
			signals++
		case <-s.opts.Stop:
			signals++
		case apiErr = <-api:
			api = nil
			log.Error("stopping the server", "err", apiErr)
			if stopping {
				continue
			}
			signals++
		}
		// An automatic stop doesn't count as an external signal.
		if !stopping {
			stopping = true
			// Before stopping shows, so no backup or pause starts once it does.
			s.backups.Close()
			s.state.mu.Lock()
			s.state.stopping = true
			s.state.mu.Unlock()
			log.Info("stopping the server")
			wg.Go(func() { stop(ctx, s.console, s.backups, log) })
			continue
		}
		switch signals {
		case 1:
			continue
		case 2:
			log.Warn("second stop signal: sending SIGTERM to the server")
			_ = s.console.Signal(syscall.SIGTERM)
		default:
			log.Warn("killing the server")
			_ = s.console.Signal(syscall.SIGKILL)
		}
	}
}

// exited ends what depends on the server and explains an exit nobody asked for.
func (s *supervisor) exited(ctx context.Context, stopping bool, apiErr error) (int, error) {
	code := s.console.ExitCode()
	s.logs.Close()
	s.opts.Log.Info("server exited", "code", code, "requested", stopping)
	// A backup ends with its server, spool file included.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	_ = s.backups.Shutdown(ctx) // an exited server has nothing left to save
	if apiErr != nil {
		return code, apiErr
	}
	if stopping {
		return code, nil
	}
	s.state.mu.Lock()
	wasReady := !s.state.lastPing.IsZero()
	s.state.mu.Unlock()
	switch {
	case code != 0 && wasReady:
		return code, fail(agentv1.ReasonServerExited, fmt.Errorf("exit code %d\n%s", code, lastLines(s.logs, 20, 3000)))
	case code != 0:
		return code, fail(agentv1.ReasonServerExited, s.startFailure(fmt.Sprintf("exit code %d", code)))
	case !wasReady && !s.console.StopAsked():
		// Forge and NeoForge exit 0 when a mod keeps the server from starting.
		return code, fail(agentv1.ReasonServerExited, s.startFailure("the server stopped before it accepted players (exit code 0)"))
	}
	return code, nil
}

// stop cancels a running backup or save pause before sending "stop", so
// saving is back on should the server not stop. A stop with saving off
// loses nothing: vanilla turns saving on for its final save
// (MinecraftServer.stopServer).
func stop(ctx context.Context, con *console.Console, backups *backup.Manager, log *slog.Logger) {
	if backups.Running() {
		log.Info("aborting the running backup or save pause first")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	err := backups.Shutdown(ctx)
	cancel()
	if err != nil {
		log.Warn("save-on was not confirmed before stopping the server", "err", err)
	}
	if err := con.Command("stop"); err != nil && !errors.Is(err, console.ErrNotRunning) {
		log.Warn("sending stop", "err", err)
		_ = con.Signal(syscall.SIGTERM)
	}
}

func lastLines(logs *console.Buffer, n, maxBytes int) string {
	out := strings.Join(logs.Tail(n), "\n")
	if len(out) > maxBytes {
		out = strings.ToValidUTF8(out[len(out)-maxBytes:], "")
	}
	return out
}
