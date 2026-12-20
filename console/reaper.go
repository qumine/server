package console

import (
	"errors"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// reap waits until pid exited and returns its code. As PID 1 the agent
// inherits orphans and must reap every child, so each pass reaps them all
// and drops the other statuses; otherwise it waits for pid alone.
func reap(pid int) int {
	target := pid
	if os.Getpid() == 1 {
		target = -1
	}
	sigs := make(chan os.Signal, 16)
	signal.Notify(sigs, syscall.SIGCHLD)
	defer signal.Stop(sigs)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		for {
			var ws syscall.WaitStatus
			got, err := syscall.Wait4(target, &ws, syscall.WNOHANG, nil)
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if got <= 0 || err != nil {
				break
			}
			if got == pid {
				return statusCode(ws)
			}
		}
		select {
		case <-sigs:
		case <-tick.C:
		}
	}
}

func statusCode(ws syscall.WaitStatus) int {
	switch {
	case ws.Exited():
		return ws.ExitStatus()
	case ws.Signaled():
		return 128 + int(ws.Signal())
	}
	return 1
}
