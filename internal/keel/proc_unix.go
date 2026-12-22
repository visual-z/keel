//go:build !windows

package keel

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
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

// terminateTaggedProcs finds and terminates any same-UID descendant processes
// that escaped the child's process group via setsid/setpgid (such as
// swiftpm-xctest-helper, PTY test harnesses, or background daemons) by
// matching the unique KEEL_RUN_ID environment token injected into the child.
func terminateTaggedProcs(token string, grace time.Duration) {
	if token == "" {
		return
	}
	pids := findTaggedPIDs(token)
	if len(pids) == 0 {
		return
	}
	selfPGID, _ := syscall.Getpgid(os.Getpid())
	signalAll := func(sig syscall.Signal) {
		for _, pid := range pids {
			if pgid, err := syscall.Getpgid(pid); err == nil && pgid > 1 && pgid != selfPGID {
				_ = syscall.Kill(-pgid, sig)
			}
			_ = syscall.Kill(pid, sig)
		}
	}
	signalAll(syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		any := false
		for _, pid := range pids {
			if pidAlive(pid) {
				any = true
				break
			}
		}
		if !any {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	signalAll(syscall.SIGKILL)
}

func findTaggedPIDs(token string) []int {
	if token == "" {
		return nil
	}
	selfPID := os.Getpid()
	selfPPID := os.Getppid()
	needle := runTokenEnv + "=" + token
	if runtime.GOOS == "linux" {
		return findTaggedPIDsProcFS(needle, selfPID, selfPPID)
	}
	return findTaggedPIDsPS(needle, selfPID, selfPPID)
}

func findTaggedPIDsProcFS(needle string, selfPID, selfPPID int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	want := []byte(needle)
	var out []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == selfPID || pid == selfPPID {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err != nil {
			continue
		}
		for _, kv := range bytes.Split(b, []byte{0}) {
			if bytes.Equal(kv, want) {
				out = append(out, pid)
				break
			}
		}
	}
	return out
}

func findTaggedPIDsPS(needle string, selfPID, selfPPID int) []int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "ewwx").Output()
	if err != nil {
		return nil
	}
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		if !envTokenPresent(line, needle) {
			continue
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil || pid <= 1 || pid == selfPID || pid == selfPPID {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

func envTokenPresent(line, needle string) bool {
	idx := 0
	for {
		pos := strings.Index(line[idx:], needle)
		if pos < 0 {
			return false
		}
		start := idx + pos
		end := start + len(needle)
		leftOK := start > 0 && (line[start-1] == ' ' || line[start-1] == '\t')
		rightOK := end == len(line) || line[end] == ' ' || line[end] == '\t' || line[end] == '\r'
		if leftOK && rightOK {
			return true
		}
		idx = start + 1
	}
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
