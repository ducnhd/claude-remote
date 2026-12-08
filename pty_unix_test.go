//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStopKillsChildProcesses(t *testing.T) {
	skipWithoutSh(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	// The agent starts a background child that ignores SIGHUP (nohup, a dev
	// server), which closing the pty alone would not end.
	tm := NewTerminalManager("sh", []string{"-c", "trap '' HUP; sleep 300 & echo $! > " + pidFile + "; wait"})
	if err := tm.StartInDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	var pid int
	for deadline := time.Now().Add(3 * time.Second); pid == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
	}
	if pid == 0 {
		t.Fatal("child never started")
	}
	tm.Stop()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if syscall.Kill(pid, 0) != nil {
			return // gone
		}
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("child %d outlived Stop", pid)
}
