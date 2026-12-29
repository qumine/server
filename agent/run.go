// Package agent prepares the volume and runtime, supervises the game and serves the API.
package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	"github.com/qumine/server/jvm"
	"github.com/qumine/server/modpack"
	"github.com/qumine/server/monitoring"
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
	maxHeap             int64  // the GC log follower's estimate
	releases            dist.Releases
	observe             func(dist.Progress)
	refuses             func(command string) error // commands from outside
	hostname            string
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
	QuestionGrace      time.Duration // to stop after a question of Forge was cancelled
}

func (o *Options) defaults() {
	o.ListenAddr = cmp.Or(o.ListenAddr, fmt.Sprintf(":%d", runtimev1.AgentPort))
	o.AccessPollInterval = cmp.Or(o.AccessPollInterval, 5*time.Second)
	o.PingInterval = cmp.Or(o.PingInterval, 2*time.Second)
	o.ReadyPingInterval = cmp.Or(o.ReadyPingInterval, 5*time.Second)
	o.QuestionGrace = cmp.Or(o.QuestionGrace, time.Minute)
	if o.Output == nil {
		o.Output = os.Stdout
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	o.Downloader.UserAgent = o.UserAgent
	if o.hostname == "" {
		name, _ := os.Hostname()
		o.hostname = cmp.Or(name, "unknown")
	}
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

func run(ctx context.Context, opts Options) (int, error) {
	log, paths := opts.Log, opts.Paths
	cfg, ri, err := loadServer(&opts)
	if err != nil {
		return 1, err
	}
	if opts.releases != nil {
		// A container may have been killed in the middle of an install.
		if err := os.RemoveAll(dist.RuntimeDir); err != nil {
			return 1, fail(agentv1.ReasonPrepareFailed, err)
		}
		defer os.RemoveAll(dist.RuntimeDir)
	}
	acc, accData, err := config.LoadAccess(paths.Access)
	if err != nil {
		return 1, fail(agentv1.ReasonInvalidConfig, err)
	}
	if accData == nil && paths.AccessNamed {
		return 1, fail(agentv1.ReasonInvalidConfig, fmt.Errorf("the access file %s is missing", paths.Access))
	}
	d, err := openData(paths.Data)
	if err != nil {
		return 1, fail(agentv1.ReasonPrepareFailed, err)
	}
	defer d.Close()
	d.Freeze()
	am := &access.Manager{Dir: d, Resolver: opts.Resolver, Log: log, Pumpkin: ri.Type == runtimev1.SoftwarePumpkin, Names: listsOfNames(ri)}
	st := &state{dataDir: paths.Data, preparing: true, bedrock: ri.Type == runtimev1.SoftwareBedrock, usage: usageCache{log: log}}
	var bm *access.BedrockManager
	switch {
	case ri.Type != runtimev1.SoftwareBedrock && acc.Bedrock != nil:
		return 1, fail(agentv1.ReasonInvalidConfig, errors.New("access.bedrock is for Bedrock Dedicated Server only"))
	case ri.Type != runtimev1.SoftwareBedrock:
		st.access = am
	case len(acc.Operators) > 0 || acc.Allowlist != nil && (acc.Allowlist.Enabled || len(acc.Allowlist.Players) > 0):
		return 1, fail(agentv1.ReasonInvalidConfig, errors.New("Bedrock Dedicated Server takes its operators and allowlist from access.bedrock"))
	default:
		bm = &access.BedrockManager{Dir: d, Log: log, Online: st.onlinePlayers}
		st.bedrockAccess = bm
	}
	warned := false
	st.onReady = func() error {
		err := modpack.LibrariesWork(d)
		if err != nil && !warned {
			warned = true
			log.Warn("could not record that the server runs with its mods; trying again at the next ping", "err", err)
		}
		return err
	}
	logs := console.NewBuffer(10000)
	con := console.New(logs)
	backups := &backup.Manager{LiveTimeout: opts.LiveBackupTimeout, DataDir: paths.Data, OriginFile: filepath.Join(runtimev1.AgentTokenDir, "backup-origin"), Console: con, UserAgent: opts.UserAgent, Log: log, NoFlush: noFlush(ri)}

	// Liveness must answer while addons download, and the API serves until
	// the server exited, also after a stop request.
	apiCtx, stopAPI := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAPI()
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
	liveBackups := backups
	if ri.Type.Native() {
		liveBackups = nil
	}
	if jvm.AsksQuestions(ri) {
		opts.refuses = refuseAnswer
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
	retryAccess, err := prepareUntilStopped(ctx, opts, cfg, acc, ri, d, apiDone)
	if errors.Is(err, errStopRequested) {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}

	if ri, err = withQueuedLogging(ri); err != nil {
		return 1, err
	}
	mods, err := modpack.CountMods(d)
	if err != nil {
		return 1, fail(agentv1.ReasonPrepareFailed, err)
	}
	spec := launchSpec(opts, cfg, ri, mods)
	var questions *questionWatch
	if jvm.AsksQuestions(ri) {
		questions = &questionWatch{con: con, log: log, grace: opts.QuestionGrace, edits: d.Edits}
		if questions.approved, questions.approvedAt, err = takeQuestion(d, cfg, ri, time.Now()); err != nil {
			return 1, err
		}
		spec.Filter, spec.TooLong = questions.observe, questions.tooLong
		onReady := st.onReady
		st.onReady = func() error {
			questions.started()
			return onReady()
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
		measurements = attachProbe(&spec, ri.Type == runtimev1.SoftwareFolia, st.voice != nil)
		if measurements != nil {
			defer spec.Telemetry.Close()
		} else if st.voice != nil {
			log.Warn("shared voice unavailable: the measurement probe is missing or failed to attach")
		}
	}
	sw := cfg.Server.Software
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
	if !ri.Type.Native() {
		wg.Go(func() { watchNewWorld(runCtx, d, log) })
	}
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
		monitor(runCtx, st, statusPing(ri), opts.GameAddr, cfg.Server.ProxyProtocol == runtimev1.ProxyProtocolV2, opts.PingInterval, opts.ReadyPingInterval, opts.UnresponsiveTimeout, unresponsive, log)
	})
	if g := cfg.Server.Game; ri.Type == runtimev1.SoftwarePumpkin && g.Difficulty != nil && (g.Hardcore == nil || !*g.Hardcore) {
		wg.Go(func() { setDifficulty(runCtx, st, con, *g.Difficulty, opts.PingInterval, log) })
	}
	if bm != nil {
		bm.AllowlistDefault = setup.BedrockAllowlist(d, cfg.Server, acc.Bedrock == nil || acc.Bedrock.Allowlist == nil)
		wg.Go(func() {
			watchAccess(runCtx, paths.Access, paths.AccessNamed, accData, nil, opts.AccessPollInterval, log, func(a *runtimev1.Access) error {
				return bm.ApplyLive(runCtx, a, con)
			})
		})
		wg.Go(func() { learnPlayers(runCtx, bm, opts.AccessPollInterval, log) })
	} else {
		opLevel := setup.OpPermissionLevel(d)
		if ri.Type == runtimev1.SoftwarePumpkin {
			opLevel = setup.PumpkinOpLevel(d)
		}
		var retry *runtimev1.Access
		if retryAccess {
			retry = acc
		}
		wg.Go(func() {
			watchAccess(runCtx, paths.Access, paths.AccessNamed, accData, retry, opts.AccessPollInterval, log, func(a *runtimev1.Access) error {
				return am.ApplyLive(runCtx, a, con, opLevel)
			})
		})
	}
	s := &supervisor{opts: opts, state: st, console: con, logs: logs, backups: backups, apiDone: apiDone, unresponsive: unresponsive,
		software: modpack.Software{Type: ri.Type, Version: ri.Version, LoaderVersion: ri.LoaderVersion}}
	code, err := s.wait(ctx, &wg)
	if questions != nil {
		if asked, unsure := questions.unanswered(); asked != nil {
			if con.StopAsked() {
				// So nobody knows whether it would have ended by itself.
				unsure = cmp.Or(unsure, "the server was told to stop")
			}
			return 1, recordQuestion(d, cfg, ri, asked, unsure, log)
		}
	}
	return code, err
}

// loadServer reads the configuration and the image's metadata, and checks
// them before anything is written. It sets what opts derives from them.
func loadServer(opts *Options) (*runtimev1.Config, *config.RuntimeInfo, error) {
	cfg, err := config.LoadConfig(opts.Paths.Config)
	if err != nil {
		return nil, nil, fail(agentv1.ReasonInvalidConfig, err)
	}
	if !cfg.Server.EULAAccepted {
		return nil, nil, fail(agentv1.ReasonInvalidConfig, errors.New(
			"the Minecraft EULA (https://aka.ms/MinecraftEULA) is not accepted: set server.eulaAccepted in the runtime configuration (spec.eula.accepted with the Operator)"))
	}
	ri, releases, err := loadImage(cfg, "", opts.Paths.RuntimeInfo, opts.Log)
	if err != nil {
		return nil, nil, err
	}
	if err := world.CheckPolicy(opts.Paths.Data, cfg.Server.Software.Type, cfg.Server.WorldPolicy); err != nil {
		return nil, nil, fail(agentv1.ReasonInvalidConfig, err)
	}
	opts.releases = releases
	opts.gameDir = opts.Paths.Data
	opts.maxHeap = jvm.MaxHeap(jvmInput(cfg, ri))
	port := runtimev1.GamePort
	if ri.Type == runtimev1.SoftwareBedrock {
		port = runtimev1.BedrockPort
		opts.gameDir = dist.RuntimeDir
	}
	opts.GameAddr = cmp.Or(opts.GameAddr, fmt.Sprintf("127.0.0.1:%d", port))
	return cfg, ri, nil
}

func openData(dir string) (*datadir.Dir, error) {
	if err := datadir.CheckStateDir(dir); err != nil {
		return nil, fmt.Errorf("data directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, datadir.StateDir), 0o755); err != nil {
		return nil, fmt.Errorf("data directory: %w", err)
	}
	d, err := datadir.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("opening data directory: %w", err)
	}
	return d, nil
}

// prepareUntilStopped cancels preparation at a stop signal or when the API
// fails, and always waits for it. A stop ends the agent without a server,
// whatever preparation returned: the error is then errStopRequested.
func prepareUntilStopped(ctx context.Context, opts Options, cfg *runtimev1.Config, acc *runtimev1.Access, ri *config.RuntimeInfo, d *datadir.Dir, apiDone <-chan error) (retryAccess bool, err error) {
	prepCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	prepared := make(chan error, 1)
	go func() {
		var err error
		retryAccess, err = prepare(prepCtx, opts, cfg, acc, ri, d)
		prepared <- err
	}()
	var apiErr error
	select {
	case err = <-prepared:
	case <-opts.Stop:
		opts.Log.Info("stop signal during preparation")
		cancel(errStopRequested)
		err = <-prepared
	case apiErr = <-apiDone:
		cancel(apiErr)
		err = <-prepared
	}
	if errors.Is(context.Cause(prepCtx), errStopRequested) || ctx.Err() != nil {
		return false, errStopRequested
	}
	return retryAccess, cmp.Or(apiErr, err)
}

func launchSpec(opts Options, cfg *runtimev1.Config, ri *config.RuntimeInfo, packMods int) console.Spec {
	spec := console.Spec{Dir: opts.gameDir, Env: serverEnv(cfg), Output: opts.Output}
	switch ri.Type {
	case runtimev1.SoftwarePumpkin:
		spec.Path = filepath.Join(dist.RuntimeDir, "pumpkin")
	case runtimev1.SoftwareBedrock:
		spec.Path = filepath.Join(opts.gameDir, "bedrock_server")
	default:
		spec.Path = cmp.Or(opts.Java, jvm.Java())
		var refused []string
		in := jvmInput(cfg, ri)
		in.PackMods = packMods
		spec.Args, refused = jvm.Args(in)
		if len(refused) > 0 {
			opts.Log.Warn("ignoring system properties the runtime manages", "properties", refused)
		}
		if ri.Type == runtimev1.SoftwareForge && dist.CompareVersions(ri.Version, "1.14") < 0 {
			spec.Rewrite = oldForgeCommand
		}
	}
	return spec
}

// oldForgeCommand is a command as Forge before 1.14 wants it. If a world has
// blocks of a mod that is gone, it asks before it starts, and takes these
// answers only with a slash. They mean the same with one later on.
func oldForgeCommand(cmd string) string {
	switch strings.ToLower(strings.TrimSpace(cmd)) {
	case "fml confirm", "fml cancel", "stop":
		return "/" + strings.TrimSpace(cmd)
	}
	return cmd
}

func jvmInput(cfg *runtimev1.Config, ri *config.RuntimeInfo) jvm.Input {
	return jvm.Input{
		JVM: cfg.Server.JVM, TimeZone: cfg.Server.TimeZone, Runtime: ri,
		MemoryLimit: cgroup.MemoryLimit(cgroupRoot), ProcessorLimit: cgroup.ProcessorLimit(cgroupRoot),
	}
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
