//go:build !linux

package datadir

import "syscall"

// SyncFS writes everything pending to disk. syncfs is Linux-only; the agent
// runs on Linux, so this serves development machines.
func SyncFS(string) error { return syscall.Sync() }
