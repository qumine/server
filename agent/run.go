// Package agent prepares the volume and runtime, supervises the game and serves the API.
package agent

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"
	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/access"
	"github.com/qumine/server/backup"
	"github.com/qumine/server/cgroup"
	"github.com/qumine/server/config"
	"github.com/qumine/server/console"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/fetch"
	"github.com/qumine/server/internal/monitoring"
	"github.com/qumine/server/jvm"
	"github.com/qumine/server/setup"
	"github.com/qumine/server/voice"
	"github.com/qumine/server/world"
)

type Options struct {
	Paths               config.Paths
	ListenAddr          string
	MetricsAddr         string
	UserAgent           string
	GameAddr            string // where the readiness ping goes
	gameDir             string // the child process working directory
	releases            dist.Releases
	observe             func(dist.Progress)
	Output              io.Writer
	Log                 *slog.Logger
	Stop                <-chan os.Signal
	UnresponsiveTimeout time.Duration
	LiveBackupTimeout   time.Duration

	// Overrides for tests.
	Listener           net.Listener // instead of listening on ListenAddr
	Java               string
	Downloader         fetch.Downloader
	Resolver           access.Resolver
	AccessPollInterval time.Duration
	PingInterval       time.Duration
	ReadyPingInterval  time.Duration // once the server is ready
}

func (o *Options) defaults() {
	o.ListenAddr = cmp.Or(o.ListenAddr, fmt.Sprintf(":%d", runtimev1.AgentPort))
	o.AccessPollInterval = cmp.Or(o.AccessPollInterval, 5*time.Second)
	o.PingInterval = cmp.Or(o.PingInterval, 2*time.Second)
	o.ReadyPingInterval = cmp.Or(o.ReadyPingInterval, 5*time.Second)
	if o.Output == nil {
		o.Output = os.Stdout
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	o.Downloader.UserAgent = o.UserAgent
	if o.Resolver == nil {
		o.Resolver = &access.MojangResolver{UserAgent: o.UserAgent}
	}
}

// failure is written to the termination log as "<Reason>: <message>".
type failure struct {
	reason string
	err    error
}

func (f *failure) Error() string { return f.reason + ": " + f.err.Error() }
func (f *failure) Unwrap() error { return f.err }

func fail(reason string, err error) error { return &failure{reason: reason, err: err} }

// errStopRequested ends preparation at a stop signal.
var errStopRequested = errors.New("stop requested")

// Run returns the server's exit code, so /stop and a stop after SIGTERM
// both exit 0.
func Run(ctx context.Context, opts Options) int {
	opts.defaults()
	log := opts.Log
	code, err := run(ctx, opts)
	if err != nil {
		// The termination message also contains the last game console lines.
		// Keep those out of the structured operational stream.
		summary, _, _ := strings.Cut(err.Error(), "\n")
		log.Error("server failed", "err", summary)
		msg := err.Error()
		if _, ok := errors.AsType[*failure](err); !ok {
			msg = agentv1.ReasonPrepareFailed + ": " + msg
		}
		if werr := writeTerminationMessage(opts.Paths.Termination, msg); werr != nil {
			log.Debug("writing termination message", "err", werr)
		}
		if code == 0 {
			code = 1
		}
	}
	return code
}

func run(ctx context.Context, opts Options) (int, error) {
	log := opts.Log
	paths := opts.Paths
	cfg, err := config.LoadConfig(paths.Config)
	if err != nil {
		return 1, fail(agentv1.ReasonInvalidConfig, err)
	}
	if !cfg.Server.EULAAccepted {
		// Guards against a configuration the operator did not write.
		return 1, fail(agentv1.ReasonInvalidConfig, errors.New(
			"the Minecraft EULA (https://aka.ms/MinecraftEULA) is not accepted: set spec.eula.accepted on the MinecraftServer"))
	}
	sw := cfg.Server.Software
	ri, releases, err := loadImage(cfg, "", paths.RuntimeInfo, log)
	if err != nil {
		return 1, err
	}
	if err := world.CheckPolicy(paths.Data, sw.Type, cfg.Server.WorldPolicy); err != nil {
		return 1, fail(agentv1.ReasonInvalidConfig, err)
	}
	opts.releases = releases
	if releases != nil {
		// A container may have been killed in the middle of an install.
		if err := os.RemoveAll(dist.RuntimeDir); err != nil {
			return 1, fail(agentv1.ReasonPrepareFailed, err)
		}
		defer os.RemoveAll(dist.RuntimeDir)
	}
	opts.gameDir = paths.Data
	port := runtimev1.GamePort
	if ri.Type == runtimev1.SoftwareBedrock {
		port = runtimev1.BedrockPort
		opts.gameDir = dist.RuntimeDir
	}
	opts.GameAddr = cmp.Or(opts.GameAddr, fmt.Sprintf("127.0.0.1:%d", port))
	acc, accData, err := config.LoadAccess(paths.Access)
	if err != nil {
		return 1, fail(agentv1.ReasonInvalidConfig, err)
	}
	if err := datadir.CheckStateDir(paths.Data); err != nil {
		return 1, fail(agentv1.ReasonPrepareFailed, fmt.Errorf("data directory: %w", err))
	}
	if err := os.MkdirAll(filepath.Join(paths.Data, datadir.StateDir), 0o755); err != nil {
		return 1, fail(agentv1.ReasonPrepareFailed, fmt.Errorf("data directory: %w", err))
	}

	d, err := datadir.Open(paths.Data)
	if err != nil {
		return 1, fail(agentv1.ReasonPrepareFailed, fmt.Errorf("opening data directory: %w", err))
	}
	defer d.Close()
	d.Freeze()
	// The one Manager reports to the API and applies live changes, so they
	// share its report cache.
	am := &access.Manager{Dir: d, Resolver: opts.Resolver, Log: log}
	st := &state{dataDir: paths.Data, preparing: true, bedrock: ri.Type == runtimev1.SoftwareBedrock}
	if !ri.Type.Native() {
		st.access = am
	} else if len(acc.Operators) > 0 || acc.Allowlist != nil && (acc.Allowlist.Enabled || len(acc.Allowlist.Players) > 0) {
		return 1, fail(agentv1.ReasonInvalidConfig, errors.New("native servers manage player access in their own files"))
	}
	logs := console.NewBuffer(10000)
	con := console.New(logs)
	backups := &backup.Manager{LiveTimeout: opts.LiveBackupTimeout, DataDir: paths.Data, OriginFile: filepath.Join(runtimev1.AgentTokenDir, "backup-origin"), Console: con, UserAgent: opts.UserAgent, Log: log}

	// Liveness must answer while addons download, and the API serves until
	// the server exited, also after a stop request.
	apiCtx, stopAPI := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAPI()
	liveBackups := backups
	if ri.Type.Native() {
		liveBackups = nil
	}
	defer st.usage.stop()
	if opts.MetricsAddr != "" && opts.MetricsAddr != "0" {
		bm := newBackupMetrics()
		backups.OnComplete = bm.observe
		backups.OnSavePause = func(d time.Duration) { bm.pause.Observe(d.Seconds()) }
		stopMetrics, err := monitoring.Listen(opts.MetricsAddr, log, serverMetrics{st}, bm.count, bm.duration, bm.pause)
		if err != nil {
			return 1, fail(agentv1.ReasonPrepareFailed, err)
		}
		defer stopMetrics()
	}
	apiDone, err := startAPI(apiCtx, opts, d, st, con, logs, liveBackups)
	if err != nil {
		return 1, fail(agentv1.ReasonPrepareFailed, err)
	}
	defer func() {
		stopAPI()
		for range apiDone {
		}
	}()

	opts.observe = st.observe
	st.observe(dist.Progress{Phase: "CheckingContent"})
	// A stop signal during preparation ends the agent without a server.
	prepCtx, cancelPrep := context.WithCancelCause(ctx)
	defer cancelPrep(nil)
	prepared := make(chan error, 1)
	var retryAccess bool
	go func() {
		var err error
		retryAccess, err = prepare(prepCtx, opts, cfg, acc, ri, d)
		prepared <- err
	}()
	var apiErr error
	select {
	case err = <-prepared:
	case <-opts.Stop:
		log.Info("stop signal during preparation")
		cancelPrep(errStopRequested)
		err = <-prepared
	case apiErr = <-apiDone:
		cancelPrep(apiErr)
		err = <-prepared
	}
	if errors.Is(context.Cause(prepCtx), errStopRequested) || ctx.Err() != nil {
		return 0, nil
	}
	if apiErr != nil {
		return 1, apiErr
	}
	if err != nil {
		return 1, err
	}

	spec := console.Spec{Dir: opts.gameDir, Env: serverEnv(cfg), Output: opts.Output}
	switch ri.Type {
	case runtimev1.SoftwarePumpkin:
		spec.Path = filepath.Join(dist.RuntimeDir, "pumpkin")
	case runtimev1.SoftwareBedrock:
		spec.Path = filepath.Join(opts.gameDir, "bedrock_server")
	default:
		spec.Path = cmp.Or(opts.Java, jvm.Java())
		var refused []string
		spec.Args, refused = jvm.Args(jvm.Input{
			JVM: cfg.Server.JVM, TimeZone: cfg.Server.TimeZone, Runtime: ri,
			MemoryLimit: cgroup.MemoryLimit(cgroupRoot), ProcessorLimit: cgroup.ProcessorLimit(cgroupRoot),
		})
		if len(refused) > 0 {
			log.Warn("ignoring system properties the runtime manages", "properties", refused)
		}
	}
	var measurements *os.File
	var native *nativeMetrics
	if ri.Type.Native() {
		native = &nativeMetrics{state: st}
		spec.Filter = native.observe
	} else {
		if os.Getenv("QUMINE_VOICE_RELAY") == "true" {
			st.voice = voice.New(netip.MustParseAddrPort("127.0.0.1:24454"))
		}
		measurements = attachProbe(&spec, ri.Type == runtimev1.SoftwareFolia)
		if measurements != nil {
			defer spec.Telemetry.Close()
		}
	}
	log.Info("starting server", "software", sw.Type, "version", sw.Version, "executable", spec.Path)
	st.observe(dist.Progress{Phase: "Starting"})
	if err := con.Start(spec); err != nil {
		if measurements != nil {
			measurements.Close()
		}
		return 1, fail(agentv1.ReasonPrepareFailed, err)
	}
	st.mu.Lock()
	st.proc, st.preparing = con, false
	st.mu.Unlock()

	var wg sync.WaitGroup
	defer wg.Wait()
	runCtx, cancelRun := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRun()
	wg.Go(func() { monitorSpace(runCtx, paths.Data, log) })
	if native != nil {
		wg.Go(func() { native.run(runCtx) })
	}
	if measurements != nil {
		spec.Telemetry.Close()
		defer measurements.Close() // unblock before waiting, even if an orphan inherited fd 3
		if st.voice != nil {
			wg.Go(func() {
				if err := st.voice.Run(runCtx, ":24455"); err != nil {
					log.Error("shared voice unavailable", "err", err)
				}
			})
		}
		wg.Go(func() { st.readTicks(measurements) })
	}
	unresponsive := make(chan time.Time)
	wg.Go(func() {
		monitor(runCtx, st, opts.GameAddr, cfg.Server.ProxyProtocol == runtimev1.ProxyProtocolV2, opts.PingInterval, opts.ReadyPingInterval, opts.UnresponsiveTimeout, unresponsive, log)
	})
	if !ri.Type.Native() {
		opLevel := setup.OpPermissionLevel(paths.Data)
		var retry *runtimev1.Access
		if retryAccess {
			retry = acc
		}
		wg.Go(func() {
			watchAccess(runCtx, paths.Access, accData, retry, opts.AccessPollInterval, log, func(a *runtimev1.Access) error {
				return am.ApplyLive(runCtx, a, con, opLevel)
			})
		})
	}

	// The first stop can wait up to a minute for a backup, so it runs on
	// its own and later signals still escalate. Without its API the
	// server cannot be managed, so it is stopped like at a signal.
	signals := 0
	stopping := false
	done, api := ctx.Done(), apiDone
	for {
		select {
		case <-con.Done():
			code := con.ExitCode()
			logs.Close()
			log.Info("server exited", "code", code, "requested", stopping)
			// A backup ends with its server, spool file included.
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			_ = backups.Shutdown(sctx) // an exited server has nothing left to save
			cancel()
			if apiErr != nil {
				return code, apiErr
			}
			if code != 0 && !stopping {
				return code, fail(agentv1.ReasonServerExited, fmt.Errorf("exit code %d\n%s", code, lastLines(logs, 20, 3000)))
			}
			return code, nil
		case since := <-unresponsive:
			if stopping || !backups.CloseIfIdleSince(since) {
				continue
			}
			log.Warn("server unresponsive, requesting graceful shutdown", "timeout", opts.UnresponsiveTimeout)
		case <-done:
			done = nil
			signals++
		case <-opts.Stop:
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
			backups.Close()
			st.mu.Lock()
			st.stopping = true
			st.mu.Unlock()
			log.Info("stopping the server")
			wg.Go(func() { stop(ctx, con, backups, log) })
			continue
		}
		switch signals {
		case 1:
			continue
		case 2:
			log.Warn("second stop signal: sending SIGTERM to the server")
			_ = con.Signal(syscall.SIGTERM)
		default:
			log.Warn("killing the server")
			_ = con.Signal(syscall.SIGKILL)
		}
	}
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

// writeTerminationMessage cuts msg to the 4096 bytes Kubernetes reads.
func writeTerminationMessage(path, msg string) error {
	if path == "" {
		return nil
	}
	if len(msg) > 4096 {
		msg = strings.ToValidUTF8(msg[:4096], "")
	}
	return os.WriteFile(path, []byte(msg), 0o644)
}

func lastLines(logs *console.Buffer, n, maxBytes int) string {
	out := strings.Join(logs.Tail(n), "\n")
	if len(out) > maxBytes {
		out = strings.ToValidUTF8(out[len(out)-maxBytes:], "")
	}
	return out
}

func serverEnv(cfg *runtimev1.Config) []string {
	var env []string
	for _, e := range os.Environ() {
		k, _, _ := strings.Cut(e, "=")
		// The server has no use for the agent's settings.
		if strings.HasPrefix(k, "QUMINE_") || k == "TZ" || k == "HOME" {
			continue
		}
		env = append(env, e)
	}
	return append(env, "TZ="+cfg.Server.TimeZone, "HOME=/tmp")
}

// maxAccessBackoff bounds the wait before retrying a failed access change.
const maxAccessBackoff = 5 * time.Minute

// watchAccess polls the access file, since kubelet replaces it through a
// symlink swap, and applies the latest valid content until apply fully
// succeeds. A failed apply can leave part of a change in place, so even a
// return to the previously applied bytes is applied again. Retries back
// off, so a rate-limited player lookup is not hammered; a change is
// applied at the next poll. want, the content to apply, is nil while
// applied is fully applied.
func watchAccess(ctx context.Context, path string, applied []byte, want *runtimev1.Access, interval time.Duration, log *slog.Logger, apply func(*runtimev1.Access) error) {
	t := time.NewTicker(interval)
	defer t.Stop()
	latest, invalid := applied, []byte(nil)
	var backoff time.Duration
	var retryAt time.Time
	var readFailed bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			data, err = nil, nil
		}
		if err != nil && !readFailed {
			log.Warn("reading access file", "err", err)
		}
		readFailed = err != nil
		switch {
		case readFailed, bytes.Equal(data, latest), invalid != nil && bytes.Equal(data, invalid):
		default:
			a, err := config.ParseAccess(data)
			if err != nil {
				log.Error("ignoring invalid access file", "err", err)
				invalid = data
				break
			}
			log.Info("access file changed")
			latest, want, backoff, retryAt = data, a, 0, time.Time{}
		}
		if want == nil || time.Now().Before(retryAt) {
			continue
		}
		if err := apply(want); err != nil {
			backoff = min(max(2*backoff, interval), maxAccessBackoff)
			retryAt = time.Now().Add(backoff)
			t.Reset(interval) // polls restart here, so one lands on retryAt
			log.Error("applying access change, retrying", "err", err, "in", backoff)
			continue
		}
		want = nil
	}
}
