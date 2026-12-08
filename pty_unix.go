//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"

	"github.com/creack/pty"
)

// unixPTY is a process attached to a pty master; the embedded file carries
// Read, Write and Close.
type unixPTY struct {
	*os.File
	cmd *exec.Cmd
}

func startPTY(name string, args []string, dir string, env []string) (ptySession, error) {
	c := exec.Command(name, args...)
	c.Env = env
	if dir != "" {
		c.Dir = dir
	}
	f, err := pty.Start(c)
	if err != nil {
		return nil, err
	}
	return &unixPTY{File: f, cmd: c}, nil
}

func (p *unixPTY) Resize(rows, cols uint16) error {
	return pty.Setsize(p.File, &pty.Winsize{Rows: rows, Cols: cols})
}

func (p *unixPTY) Wait() error { return p.cmd.Wait() }

// Kill ends the whole process group: pty.Start puts the agent in its own
// session (Setsid), so dev servers and other children it started die with
// it instead of outliving the session and its deleted worktree.
func (p *unixPTY) Kill() error {
	if pid := p.cmd.Process.Pid; pid > 0 {
		if err := syscall.Kill(-pid, syscall.SIGKILL); err == nil {
			return nil
		}
	}
	return p.cmd.Process.Kill()
}
