package agent

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"os"
	"path"
	"path/filepath"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/ping"
)

// queuedLogging is Mojang's log4j configuration for old versions with the log
// queue TerminalConsole. It keeps the filter that drops log4j lookups. Paper
// 1.7.10 has the queue in a package of its own.
//
//go:embed log4j2-queued.xml
var queuedLogging []byte

// queuedLoggingFile is outside the prepared installation, whose digest the
// operator pins. /tmp is the container's own, not the data volume.
const queuedLoggingFile = "/tmp/qumine-log4j2.xml"

// queuedConsole reports whether the server prints the log queue
// TerminalConsole itself, as CraftBukkit did through 1.11. With Mojang's
// configuration, which has no such queue, its console stays empty and the
// thread that reads it takes a full CPU.
func queuedConsole(ri *config.RuntimeInfo) bool {
	return ri.Type.PaperLike() && dist.CompareVersions(ri.Version, "1.12") < 0
}

// noFlush reports whether "save-all flush" does not work. On Paper and Forge
// 1.8 to 1.9.4 it may never return, until a watchdog or the operator stops the
// server. Paper 1.7.10 has none, and the game before 1.5 ignores the word.
func noFlush(ri *config.RuntimeInfo) bool {
	return !ri.Type.Native() && (dist.CompareVersions(ri.Version, "1.5") < 0 ||
		ri.Type != runtimev1.SoftwareVanilla && dist.CompareVersions(ri.Version, "1.10") < 0)
}

// listsOfNames reports whether the game knows operators and allowlisted
// players by name alone.
func listsOfNames(ri *config.RuntimeInfo) bool {
	return !ri.Type.Native() && dist.CompareVersions(ri.Version, "1.7.6") < 0
}

// statusPing returns the ping the server understands.
func statusPing(ri *config.RuntimeInfo) func(ctx context.Context, addr string, proxy bool) (*ping.Status, error) {
	switch {
	case ri.Type == runtimev1.SoftwareBedrock:
		return func(ctx context.Context, addr string, _ bool) (*ping.Status, error) { return ping.Bedrock(ctx, addr) }
	case !ri.Type.Native() && dist.CompareVersions(ri.Version, "1.7") < 0:
		withVersion := dist.CompareVersions(ri.Version, "1.4") >= 0
		return func(ctx context.Context, addr string, _ bool) (*ping.Status, error) {
			return ping.Legacy(ctx, addr, withVersion)
		}
	}
	return ping.Ping
}

// withQueuedLogging returns ri with queuedLogging for a server that needs it.
func withQueuedLogging(ri *config.RuntimeInfo) (*config.RuntimeInfo, error) {
	if !queuedConsole(ri) {
		return ri, nil
	}
	if err := os.WriteFile(queuedLoggingFile, queuedLogging, 0o644); err != nil {
		return nil, fmt.Errorf("writing the logging configuration: %w", err)
	}
	out := *ri
	out.Log4jConfig = queuedLoggingFile
	return &out, nil
}

// installWorkingLib copies the files of ri.WorkingLib to lib/ on the volume,
// except those that are there already.
func installWorkingLib(d *datadir.Dir, ri *config.RuntimeInfo) error {
	if ri.WorkingLib == "" {
		return nil
	}
	files, err := os.ReadDir(ri.WorkingLib)
	if err != nil {
		return err
	}
	return d.Update(func() error {
		if err := d.Root().MkdirAll("lib", 0o755); err != nil {
			return err
		}
		for _, f := range files {
			want, err := os.ReadFile(filepath.Join(ri.WorkingLib, f.Name()))
			if err != nil {
				return err
			}
			name := path.Join("lib", f.Name())
			if have, err := datadir.ReadRegular(d.Root(), name, int64(len(want))); err == nil && bytes.Equal(have, want) {
				continue
			}
			if err := d.WriteFile(name, want, 0o644); err != nil {
				return fmt.Errorf("installing %s: %w", name, err)
			}
		}
		return nil
	})
}
