package agent

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
	"github.com/qumine/server/ping"
	"github.com/qumine/server/world"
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

// brokenNativeTransport reports whether the game's Netty can't read from a
// connection on amd64 with its native transport: that of 1.8.1 to 1.11.2 looks
// for a buffer's address where only Java 8 has it. The server would start, log
// an error for each connection, and never answer. The pre-releases
// have the Netty of their release. An image can leave out its Java; Java 8
// works without the native transport too.
func brokenNativeTransport(version string, java int) bool {
	return java != 8 && dist.CompareVersions(version, "1.8.1-") >= 0 && dist.CompareVersions(version, "1.12-") < 0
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

// checkUndatedWorld refuses to open a world with an older release than last
// ran it, such as 1.6.4 after 1.7.10, when the world has no data version to
// compare: before 1.9 it says nothing. Releases of one line, such as 1.8.8 and
// 1.8.9, share a format.
func checkUndatedWorld(d *datadir.Dir, ri *config.RuntimeInfo, dataVersion int32) error {
	if ri.Type.Native() || dataVersion != 0 {
		return nil
	}
	if save, _, err := world.FindSave(d.Path); err != nil || save == world.SaveNone {
		return err
	}
	var last softwareMarker
	if err := d.LoadState("software.json", &last); err != nil {
		return err
	}
	line := func(version string) string {
		parts := strings.SplitN(version, ".", 3)
		return strings.Join(parts[:min(len(parts), 2)], ".")
	}
	if last.Version != "" && dist.CompareVersions(line(last.Version), line(ri.Version)) > 0 {
		return fmt.Errorf("%s %s last ran this world, and %s is older. Restore a matching backup before downgrading", last.Type, last.Version, ri.Version)
	}
	return nil
}
