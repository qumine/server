// Package sidecar runs the optional companions of a game server, Geyser and
// BlueMap, each in its own container of the server's Pod.
package sidecar

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/qumine/server/jvm"
)

// retryDelay is the pause before a sidecar's process starts again. It
// doubles after each failure, up to retryMax, and starts over after a
// run that lasted.
const (
	retryDelay = 5 * time.Second
	retryMax   = time.Minute
)

// supervise keeps run running until ctx ends. A sidecar that exits makes the
// whole Pod unready, which would also cut off Java players, so a crash or a
// failed download is retried here instead. It logs stopped at each failure.
func supervise(ctx context.Context, log *slog.Logger, stopped string, run func(context.Context) error) {
	wait := retryDelay
	for {
		started := time.Now()
		err := run(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > retryMax {
			wait = retryDelay
		}
		log.Error(stopped, "err", err, "retryIn", wait.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, retryMax)
	}
}

// runJava runs java until it exits or ctx ends, which leaves it time to save
// and disconnect its players before the Pod's grace period ends.
func runJava(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, jvm.Java(), args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
	return cmd.Run()
}
