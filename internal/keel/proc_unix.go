//go:build !windows

package keel

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func isolationSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
}

// configureChildProc places each child in a fresh session (and process group
// with pgid == pid) detached from any controlling terminal (/dev/tty). Tests
// or tools that spawn interactive shells (zsh -i), ssh, or credential helpers
// therefore receive ENXIO on /dev/tty instead of blocking for input or stopping
// on SIGTTIN/SIGTTOU when keel itself runs inside an agent's PTY.
func configureChildProc(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func signalChildGroup(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
}

func forceKillChildGroup(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

func childGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	return err == nil || !errors.Is(err, syscall.ESRCH)
}

func terminateChildGroup(pid int, grace time.Duration) {
	if pid <= 0 {
		return
	}
	signalChildGroup(pid)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !childGroupAlive(pid) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	forceKillChildGroup(pid)
}

func signalExitCode(sig os.Signal) int {
	switch sig {
	case syscall.SIGHUP:
		return 129
	case syscall.SIGTERM:
		return 143
	default:
		return 130
	}
}
