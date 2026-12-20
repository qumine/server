package agent

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/backup"
	"github.com/qumine/server/console"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/httpapi"
)

// startAPI serves the agent API until ctx ends. The returned channel is
// closed once the API stopped, after an error if it stopped on its own.
func startAPI(ctx context.Context, opts Options, d *datadir.Dir, st *state, con httpapi.Console, logs *console.Buffer, backups *backup.Manager) (<-chan error, error) {
	s := &httpapi.Server{Token: httpapi.NewTokenSource(opts.Paths.AgentToken), Data: d, Agent: st, Log: opts.Log}
	if con != nil {
		s.Console, s.Logs = con, logs
		if backups != nil {
			s.Backups = backups
		}
	}
	ln := opts.Listener
	if ln == nil {
		var err error
		ln, err = net.Listen("tcp", opts.ListenAddr)
		if err != nil {
			return nil, fmt.Errorf("listening on %s: %w", opts.ListenAddr, err)
		}
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(opts.Log.Handler(), slog.LevelDebug)}
	var res *sampler
	if con != nil {
		// Before the JVM starts, for the GC log follower.
		res = newSampler(st, opts.Log)
		st.mu.Lock()
		st.resources = res
		st.mu.Unlock()
	}
	done := make(chan error, 1)
	go func() {
		defer close(done)
		// The sampler ends with the API, before done closes.
		sampleCtx, stopSampling := context.WithCancel(ctx)
		var sampling sync.WaitGroup
		defer func() { stopSampling(); sampling.Wait() }()
		if res != nil {
			sampling.Go(func() { res.run(sampleCtx) })
		}
		errc := make(chan error, 1)
		go func() { errc <- srv.Serve(ln) }()
		select {
		case err := <-errc:
			// Serve returns ErrServerClosed only after Shutdown or Close.
			_ = srv.Close()
			done <- fail(agentv1.ReasonAgentAPIFailed, fmt.Errorf("the agent API stopped: %w", err))
			return
		case <-ctx.Done():
		}
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			_ = srv.Close()
		}
	}()
	opts.Log.Info("agent API listening", "addr", ln.Addr().String())
	return done, nil
}

// Serve runs the API without a server, for file management on a stopped
// server's volume.
func Serve(ctx context.Context, opts Options) int {
	opts.defaults()
	if err := datadir.CheckStateDir(opts.Paths.Data); err != nil {
		opts.Log.Error("serving", "err", fmt.Errorf("data directory: %w", err))
		return 1
	}
	d, err := datadir.Open(opts.Paths.Data)
	if err != nil {
		opts.Log.Error("serving", "err", fmt.Errorf("opening data directory: %w", err))
		return 1
	}
	defer d.Close()
	st := &state{dataDir: opts.Paths.Data}
	stopCtx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-opts.Stop:
			stop()
		case <-stopCtx.Done():
		}
	}()
	done, err := startAPI(stopCtx, opts, d, st, nil, nil, nil)
	if err != nil {
		opts.Log.Error("serving", "err", err)
		return 1
	}
	code := 0
	for err := range done {
		opts.Log.Error("serving", "err", err)
		code = 1
	}
	st.usage.stop()
	return code
}
