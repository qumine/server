package console

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// Once the process exited, the agent closes the log: whichever of the two
// WaitForLine sees first, the process is not running.
func TestWaitForLineAfterExit(t *testing.T) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinR.Close()
	defer stdinW.Close()
	logs := NewBuffer(10)
	// The command is written before the exit is noticed.
	p := &Console{logs: logs, stdin: stdinW, startedAt: time.Now(), done: make(chan struct{})}
	close(p.done)
	logs.Close()
	for range 100 {
		if _, sent, err := p.WaitForLine(t.Context(), "list", func(string) bool { return true }); !sent || !errors.Is(err, ErrNotRunning) {
			t.Fatalf("sent = %v, err = %v", sent, err)
		}
	}
}

// Once the exit code arrived, the PID may belong to another process: as
// PID 1 the agent reaps the server itself, so os.Process never learns it
// exited. Signals stop there, and so do commands, which would otherwise
// fail with a broken pipe while the output still drains.
func TestExited(t *testing.T) {
	other := exec.Command("sleep", "60") // holds the reaped server's PID
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	synctest.Test(t, func(t *testing.T) {
		proc, err := os.FindProcess(other.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdinR.Close()
		outR, outW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer outW.Close()
		p := &Console{proc: proc, stdin: stdinW, done: make(chan struct{})}
		copied := make(chan struct{}) // an orphan keeps stdout open
		go p.exited(0, copied, outR)
		synctest.Wait()
		if err := p.Signal(syscall.SIGTERM); !errors.Is(err, ErrNotRunning) {
			t.Errorf("signal after the exit: %v", err)
		}
		if err := p.Command("list"); !errors.Is(err, ErrNotRunning) {
			t.Errorf("command after the exit: %v", err)
		}
		<-p.Done()
	})
}

// Outside PID 1 the console reaps only its own process: another child's
// exit status stays for whoever waits for it.
func TestReapsOnlyItsOwnChild(t *testing.T) {
	if os.Getpid() == 1 {
		t.Skip("PID 1 reaps every child")
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGCHLD)
	defer signal.Stop(sigs)
	sibling := exec.Command("sh", "-c", "exit 23")
	if err := sibling.Start(); err != nil {
		t.Fatal(err)
	}
	<-sigs // the sibling exited and waits to be reaped
	c := New(NewBuffer(10))
	if err := c.Start(Spec{Path: "/bin/sh", Args: []string{"-c", "exit 0"}}); err != nil {
		t.Fatal(err)
	}
	<-c.Done()
	if err := sibling.Wait(); err == nil || sibling.ProcessState == nil || sibling.ProcessState.ExitCode() != 23 {
		t.Errorf("the sibling's wait = %v, want exit status 23", err)
	}
}

func TestRewriteCommands(t *testing.T) {
	logs := NewBuffer(10)
	c := New(logs)
	if err := c.Start(Spec{Path: "/bin/sh", Args: []string{"-c", "read a && echo got $a"}, Rewrite: func(s string) string { return "/" + s }}); err != nil {
		t.Fatal(err)
	}
	if err := c.Command("stop"); err != nil {
		t.Fatal(err)
	}
	<-c.Done()
	if got := logs.Tail(1); len(got) != 1 || got[0] != "got /stop" {
		t.Errorf("the process read %q", got)
	}
}

func TestMessage(t *testing.T) {
	const want = "Saved the world"
	for line, ok := range map[string]bool{
		"[12:00:00] [Server thread/INFO]: §cSaved the world§r":            true,
		"[12:00:00 INFO]: CONSOLE: Saved the world":                       true,
		"2013-09-19 12:00:00 [INFO] Saved the world":                      true,
		"2013-09-19 12:00:00 [INFO] [Minecraft-Server] Saved the world":   true,
		"[12:00:00] [Server thread/INFO]: <Steve> a]: Saved the world":    false,
		"2013-09-19 12:00:00 [INFO] <Steve> a]: Saved the world":          false,
		"2013-09-19 12:00:00 [INFO] [Steve: Saved the world]":             false,
		"2013-09-19 12:00:00 [INFO] [Minecraft-Server] <Steve> x]: Saved": false,
	} {
		if got := Message(line); (got == want) != ok {
			t.Errorf("%q = %q", line, got)
		}
	}
}
