//go:build windows

package keel

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

func isolationSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

func configureChildProc(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

func signalChildGroup(pid int) {
	forceKillChildGroup(pid)
}

func forceKillChildGroup(pid int) {
	if pid > 0 {
		_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
	}
}

func childGroupAlive(pid int) bool {
	return false
}

func terminateChildGroup(pid int, _ time.Duration) {
	forceKillChildGroup(pid)
}

func terminateTaggedProcs(_ string, _ time.Duration) {}

func signalExitCode(_ os.Signal) int {
	return 130
}
