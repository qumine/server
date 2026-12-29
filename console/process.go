// Package console runs the server process: console commands go to its
// stdin, and its output passes through and fills a ring buffer.
package console

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Spec struct {
	Filter    func(string) bool // consume a native diagnostic reply before logging it
	TooLong   func()            // optional: called for a line too long for Filter, which never sees it
	Path      string
	Args      []string // without argv[0]
	Dir       string
	Env       []string
	Telemetry *os.File            // optional write end of a private pipe, child fd 3
	Rewrite   func(string) string // optional: a command as the process wants it
	Output    io.Writer           // stdout and stderr, also kept in the console's buffer
}

// Console is the server process. It exists before the process starts, so
// commands and signals answer ErrNotRunning until Start and after the exit.
type Console struct {
	logs *Buffer
	// procMu orders signals with the release of proc: once reaped, its
	// PID may be another process's.
	procMu    sync.Mutex
	proc      *os.Process
	startedAt time.Time
	stdinMu   sync.Mutex
	stdin     *os.File
	rewrite   func(string) string
	done      chan struct{}
	exitCode  int
	stopAsked atomic.Bool
}

// ErrNotRunning is returned for commands to a process that has not started
// or has exited.
var ErrNotRunning = errors.New("the server is not running")

// New returns the console of a server that is not started yet; its output
// goes to logs.
func New(logs *Buffer) *Console {
	return &Console{logs: logs, done: make(chan struct{})}
}

// Start starts the process, once.
func (c *Console) Start(spec Spec) error {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		return err
	}
	files := []*os.File{stdinR, outW, outW}
	if spec.Telemetry != nil {
		files = append(files, spec.Telemetry)
	}
	proc, err := os.StartProcess(spec.Path, append([]string{spec.Path}, spec.Args...), &os.ProcAttr{
		Dir:   spec.Dir,
		Env:   spec.Env,
		Files: files,
	})
	stdinR.Close()
	outW.Close()
	if err != nil {
		stdinW.Close()
		outR.Close()
		return fmt.Errorf("starting %s: %w", spec.Path, err)
	}
	// Running is true from startedAt on, so commands must find stdin set.
	c.stdinMu.Lock()
	c.stdin, c.rewrite = stdinW, spec.Rewrite
	c.stdinMu.Unlock()
	c.procMu.Lock()
	c.proc, c.startedAt = proc, time.Now()
	c.procMu.Unlock()
	out := spec.Output
	if out == nil {
		out = io.Discard
	}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		if spec.Filter != nil {
			br := bufio.NewReaderSize(outR, 32<<10)
			partial := false
			for {
				data, err := br.ReadSlice('\n')
				if len(data) > 0 && (partial || err != nil || !spec.Filter(strings.TrimRight(string(data), "\r\n"))) {
					_, _ = out.Write(data)
					_, _ = c.logs.Write(data)
				}
				if errors.Is(err, bufio.ErrBufferFull) && !partial && spec.TooLong != nil {
					spec.TooLong()
				}
				partial = errors.Is(err, bufio.ErrBufferFull)
				if err != nil && !partial {
					return
				}
			}
		}
		buf := make([]byte, 32<<10)
		for {
			n, err := outR.Read(buf)
			if n > 0 {
				_, _ = out.Write(buf[:n])
				_, _ = c.logs.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { c.exited(reap(proc.Pid), copied, outR) }()
	return nil
}

// exited ends the process once it was reaped with code.
func (c *Console) exited(code int, copied <-chan struct{}, outR *os.File) {
	c.procMu.Lock()
	_ = c.proc.Release()
	c.proc = nil
	c.procMu.Unlock()
	c.stdinMu.Lock()
	c.stdin.Close()
	c.stdin = nil
	c.stdinMu.Unlock()
	// An orphan holding stdout open must not delay the exit, so the
	// last output gets a moment and the pipe is closed after it.
	select {
	case <-copied:
	case <-time.After(2 * time.Second):
	}
	outR.Close()
	c.exitCode = code
	close(c.done)
}

// Command writes one console line. It must not contain newlines.
func (c *Console) Command(line string) error {
	if strings.ContainsAny(line, "\r\n") {
		return errors.New("console command must be a single line")
	}
	c.stdinMu.Lock()
	defer c.stdinMu.Unlock()
	if c.stdin == nil {
		return ErrNotRunning
	}
	if c.rewrite != nil {
		line = c.rewrite(line)
	}
	_ = c.stdin.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := io.WriteString(c.stdin, line+"\n")
	if err == nil && strings.TrimPrefix(strings.TrimSpace(line), "/") == "stop" {
		c.stopAsked.Store(true)
	}
	return err
}

// StopAsked reports whether the server was told to stop.
func (c *Console) StopAsked() bool { return c.stopAsked.Load() }

// Done is closed once the process exited.
func (c *Console) Done() <-chan struct{} { return c.done }

// Running reports whether the process started and has not exited.
func (c *Console) Running() bool {
	select {
	case <-c.done:
		return false
	default:
		return !c.StartedAt().IsZero()
	}
}

// ExitCode is valid once Done is closed: the process's own code, or
// 128+signal.
func (c *Console) ExitCode() int { return c.exitCode }

// StartedAt is zero until Start.
func (c *Console) StartedAt() time.Time {
	c.procMu.Lock()
	defer c.procMu.Unlock()
	return c.startedAt
}

func (c *Console) Signal(sig os.Signal) error {
	c.procMu.Lock()
	defer c.procMu.Unlock()
	if c.proc == nil {
		return ErrNotRunning
	}
	return c.proc.Signal(sig)
}

// WaitForLine sends command and returns the first console line match
// accepts. It subscribes before sending, so a fast answer is not missed.
// sent reports whether the command was written.
func (c *Console) WaitForLine(ctx context.Context, command string, match func(line string) bool) (line string, sent bool, err error) {
	_, sub := c.logs.Subscribe(0, 4096)
	defer sub.Close()
	if err := c.Command(command); err != nil {
		return "", false, err
	}
	for {
		select {
		case <-ctx.Done():
			return "", true, ctx.Err()
		case <-c.done:
			return "", true, ErrNotRunning
		case line, ok := <-sub.C:
			if !ok {
				if !c.Running() {
					return "", true, ErrNotRunning // the agent closes the log after an exit
				}
				return "", true, errors.New("the console printed faster than the answer could be read")
			}
			if match(line) {
				return line, true, nil
			}
		}
	}
}

// oldPrefix is the log prefix before 1.7, with the logger's name on Forge.
var oldPrefix = regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d \[[A-Z]+\] (?:\[Minecraft(?:-Server)?\] )?`)

// formatting is a Minecraft formatting code, such as §c for red.
var formatting = regexp.MustCompile(`§.`)

// Message is a console line's text after the log prefix ("[12:00:00]
// [Server thread/INFO]: ", Paper's "[12:00:00 INFO]: ", "2013-09-19 12:00:00
// [INFO] " before 1.7), without Paper's
// "System chat: " or, on 1.7.10, "CONSOLE: ", and without the formatting
// codes that Forge and Paper keep in answers before 1.13. Chat keeps its
// "<name> " and broadcasts their "[name: ", so players cannot fake an answer.
func Message(line string) string {
	var msg string
	if old := oldPrefix.FindString(line); old != "" {
		msg = line[len(old):] // chat may contain "]: "
	} else if _, after, ok := strings.Cut(line, "]: "); ok {
		msg = after
	} else {
		return ""
	}
	msg = strings.TrimPrefix(formatting.ReplaceAllString(msg, ""), "System chat: ")
	return strings.TrimPrefix(msg, "CONSOLE: ")
}

// Answer accepts a line whose message starts with one of want, in any
// case: the server spells a player name as the account does.
func Answer(want ...string) func(line string) bool {
	return func(line string) bool { return startsWithAny(Message(line), want) }
}

// PlainAnswer is Answer for Pumpkin, which prints its answers to the console
// without a prefix. Everything it logs, chat included, starts with the time,
// so players cannot fake one.
func PlainAnswer(want ...string) func(line string) bool {
	return func(line string) bool { return startsWithAny(line, want) }
}

func startsWithAny(msg string, want []string) bool {
	return slices.ContainsFunc(want, func(w string) bool {
		return len(msg) >= len(w) && strings.EqualFold(msg[:len(w)], w)
	})
}
