// Command qumine-agent is the runtime image's entrypoint (api/runtime/v1,
// api/agent/v1). It has no Kubernetes credentials: plugins and mods run in
// the same Pod.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/agent"
	"github.com/qumine/server/backup"
	"github.com/qumine/server/config"
	"github.com/qumine/server/monitoring"
	"github.com/qumine/server/sidecar"
)

// version is the release, set at build time with -ldflags "-X main.version=...".
var version string

// buildVersion is version, or else the main module's version and the VCS
// revision from the build information.
func buildVersion() string {
	if version != "" {
		return version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return info.Main.Version + " (" + s.Value + ")"
		}
	}
	return info.Main.Version
}

func usage() {
	fmt.Fprintf(os.Stderr, `usage: qumine-agent <command> [flags]

commands:
  run                  prepare the data directory, run the server and serve the API (default)
  check                validate the selected game, pack and optional world without installing
  geyser               run the verified standalone Bedrock translator sidecar
  bluemap              render the world as a web map beside a Java server
  bedrock-check        read a Bedrock server card and optionally wait for real players
  serve --no-server    serve the API on the data directory without starting the server
  job                  run the one-shot job in $QUMINE_JOB_REQUEST (default /etc/qumine/job/request.json)
  version              print the version
`)
}

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	userAgent := "QuMine-Server/" + buildVersion() + " (https://github.com/qumine/server)"
	// The agent shares the container's memory limit with the JVM.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(96 << 20)
	}
	cmd := "run"
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		cmd, args = args[0], args[1:]
	}
	log, err := monitoring.Logger(os.Stderr, "qumine-agent")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	paths := config.PathsFromEnv()
	listenDefault := fmt.Sprintf(":%d", runtimev1.AgentPort)

	switch cmd {
	case "geyser":
		return runSidecar(args, "Geyser", func(ctx context.Context) error { return sidecar.RunGeyser(ctx, userAgent, log) }, log)
	case "bluemap":
		return runSidecar(args, "BlueMap", func(ctx context.Context) error { return sidecar.RunBlueMap(ctx, userAgent, log) }, log)
	case "bedrock-check":
		return bedrockCheck(args)
	case "check":
		fs := flag.NewFlagSet("check", flag.ExitOnError)
		fs.StringVar(&paths.Config, "config", paths.Config, "runtime configuration JSON")
		versions := fs.String("versions", "", "release manifest (defaults to the image manifest)")
		volume := fs.String("data", "", "optional existing volume to check read-only")
		prepare := fs.Bool("prepare-runtime", false, "prepare unbundled Java software in this disposable image and report a reusable SHA-256 pin")
		termination := fs.String("termination-log", "", "optional path for the result of an upgrade Job")
		if !parseFlags(fs, args) {
			return 2
		}
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer cancel()
		return agent.CheckJob(ctx, paths, *versions, *volume, *termination, userAgent, *prepare)
	case "run":
		fs := flag.NewFlagSet("run", flag.ExitOnError)
		liveTimeout := fs.Duration("live-backup-timeout", backup.DefaultLiveTimeout, "total live backup deadline before save-on cleanup")
		timeout := fs.Duration("unresponsive-timeout", 0, "request stop after continuous status ping failures following readiness (0 disables)")
		metrics := fs.String("metrics-bind-address", "0", "private Prometheus listener (0 disables)")
		listen := fs.String("listen-address", listenDefault, "address of the agent API")
		if !parseFlags(fs, args) {
			return 2
		}
		if *liveTimeout <= 0 {
			fmt.Fprintln(os.Stderr, "--live-backup-timeout must be positive")
			return 2
		}
		if *timeout < 0 {
			fmt.Fprintln(os.Stderr, "--unresponsive-timeout must be nonnegative")
			return 2
		}
		stop := make(chan os.Signal, 4)
		signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
		defer signal.Stop(stop)
		return agent.Run(context.Background(), agent.Options{Paths: paths, ListenAddr: *listen, MetricsAddr: *metrics, LiveBackupTimeout: *liveTimeout, UnresponsiveTimeout: *timeout, UserAgent: userAgent, Log: log, Stop: stop})
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		listen := fs.String("listen-address", listenDefault, "address of the agent API")
		noServer := fs.Bool("no-server", false, "serve the API without starting the server (required)")
		if !parseFlags(fs, args) {
			return 2
		}
		if !*noServer {
			fmt.Fprintln(os.Stderr, "serve needs --no-server (use run to start the server)")
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		return agent.Serve(ctx, agent.Options{Paths: paths, ListenAddr: *listen, Log: log})
	case "job":
		fs := flag.NewFlagSet("job", flag.ExitOnError)
		request := fs.String("request", paths.JobRequest, "job request file")
		termination := fs.String("termination-log", paths.Termination, "where the JobResult is written")
		if !parseFlags(fs, args) {
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		return backup.RunJob(ctx, backup.JobOptions{RequestPath: *request, DataDir: paths.Data, TerminationPath: *termination, UserAgent: userAgent, Log: log})
	case "version":
		fmt.Println(buildVersion())
	case "help":
		usage()
	default:
		usage()
		return 2
	}
	return 0
}

// parseFlags refuses leftover arguments: package flag stops at the first one
// and would ignore the flags after it.
func parseFlags(fs *flag.FlagSet, args []string) bool {
	_ = fs.Parse(args) // exits on an error
	if fs.NArg() == 0 {
		return true
	}
	fmt.Fprintf(fs.Output(), "unexpected argument %q\n", fs.Arg(0))
	fs.Usage()
	return false
}

func runSidecar(args []string, name string, run func(context.Context) error, log *slog.Logger) int {
	if len(args) != 0 {
		usage()
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Error(name+" sidecar stopped", "err", err)
		return 1
	}
	return 0
}
