package agent

import (
	_ "embed"
	"fmt"
	"os"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/config"
	"github.com/qumine/server/dist"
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

// flushHangs reports whether "save-all flush" may never return, until a
// watchdog or the operator stops the server. It does so on Paper and Forge
// 1.8 to 1.9.4, and Paper 1.7.10 has no flush. The game itself flushes in
// every version.
func flushHangs(ri *config.RuntimeInfo) bool {
	return ri.Type != runtimev1.SoftwareVanilla && !ri.Type.Native() && dist.CompareVersions(ri.Version, "1.10") < 0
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
