//go:build darwin || linux

package keel

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHelperPTYLeader(t *testing.T) {
	if os.Getenv("KEEL_TEST_PTY_HELPER") != "1" {
		if false {
			t.Fatal("helper inactive")
		}
		return
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("leader itself must have a controlling tty: %v", err)
	}
	_ = tty.Close()

	dir := os.Getenv("KEEL_TEST_PTY_DIR")
	res, err := Run(dir, nil, 5*time.Second, "", "sh", "-c",
		"if (: </dev/tty) 2>/dev/null; then echo CHILD_HAS_TTY; else echo CHILD_NO_TTY; fi")
	if err != nil || res.Code != 0 || !strings.Contains(res.Stdout, "CHILD_NO_TTY") {
		t.Fatalf("probe child kept /dev/tty or failed: err=%v code=%d out=%q", err, res.Code, res.Out)
	}
	fmt.Print(res.Stdout)

	if exists("/bin/zsh") {
		zres, zerr := Run(dir, []string{"HOME=" + dir, "PATH=/usr/bin:/bin", "TERM=dumb"}, 5*time.Second,
			"echo ZSH_INTERACTIVE_OK\nexit\n", "/bin/zsh", "-f", "-i")
		if zerr != nil || zres.Code != 0 || !strings.Contains(zres.Out, "ZSH_INTERACTIVE_OK") {
			t.Fatalf("interactive zsh under Run failed or hung: err=%v code=%d out=%q", zerr, zres.Code, zres.Out)
		}
	}
}

func TestRunDetachesFromControllingTerminalEvenInsideAPTY(t *testing.T) {
	master, slave, err := openPTY()
	if err != nil {
		t.Fatalf("openPTY: %v", err)
	}
	defer master.Close()

	exe, err := os.Executable()
	if err != nil {
		slave.Close()
		t.Fatalf("Executable: %v", err)
	}
	dir := t.TempDir()
	var out bytes.Buffer
	cmd := exec.Command(exe, "-test.run=^TestHelperPTYLeader$")
	cmd.Stdin = slave
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.Env = append(os.Environ(), "KEEL_TEST_PTY_HELPER=1", "KEEL_TEST_PTY_DIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		slave.Close()
		t.Fatalf("start PTY leader: %v", err)
	}
	_ = slave.Close()
	go func() { _, _ = io.Copy(io.Discard, master) }()

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("PTY leader failed: %v\n%s", err, out.String())
		}
	case <-time.After(10 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		t.Fatalf("PTY leader hung on controlling terminal:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "CHILD_NO_TTY") || strings.Contains(out.String(), "CHILD_HAS_TTY") {
		t.Fatalf("child kept controlling terminal /dev/tty:\n%s", out.String())
	}
}

func TestHelperDetachedPipeHolder(t *testing.T) {
	mode := os.Getenv("KEEL_TEST_PIPE_HELPER")
	switch mode {
	case "":
		if false {
			t.Fatal("helper inactive")
		}
		return
	case "child":
		time.Sleep(4 * time.Second)
	case "parent":
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command(exe, "-test.run=^TestHelperDetachedPipeHolder$")
		c.Env = append(os.Environ(), "KEEL_TEST_PIPE_HELPER=child")
		c.Stdout = os.Stdout
		c.Stderr = os.Stderr
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(os.Getenv("KEEL_TEST_HOLDER_PID"), []byte(strconv.Itoa(c.Process.Pid)), 0o644)
		fmt.Println("PARENT_DONE")
	}
}

func TestRunDoesNotHangWhenDetachedGrandchildKeepsStdoutPipeOpen(t *testing.T) {
	oldDelay := procWaitDelay
	procWaitDelay = 150 * time.Millisecond
	t.Cleanup(func() { procWaitDelay = oldDelay })

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "holder.pid")
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
	})

	start := time.Now()
	type outcome struct {
		res Result
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		r, e := Run(dir, append(os.Environ(), "KEEL_TEST_PIPE_HELPER=parent", "KEEL_TEST_HOLDER_PID="+pidFile),
			0, "", exe, "-test.run=^TestHelperDetachedPipeHolder$")
		ch <- outcome{r, e}
	}()
	var got outcome
	select {
	case got = <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("Run hung on leaked grandchild stdout pipe past WaitDelay")
	}
	if got.err != nil || got.res.Code != 0 || !strings.Contains(got.res.Stdout, "PARENT_DONE") {
		t.Fatalf("got err=%v code=%d out=%q", got.err, got.res.Code, got.res.Out)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Run waited %v for 10s detached grandchild instead of WaitDelay", elapsed)
	}
}

func TestCleanupOnSignalTerminatesActiveChildProcessGroups(t *testing.T) {
	oldGrace := procKillGrace
	procKillGrace = 80 * time.Millisecond
	t.Cleanup(func() {
		procKillGrace = oldGrace
		shuttingDown.Store(false)
	})

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	done := make(chan Result, 1)
	go func() {
		r, _ := Run(dir, nil, 30*time.Second, "", "sh", "-c",
			fmt.Sprintf("echo $$ > %q; sleep 30 & wait", pidFile))
		done <- r
	}()

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				childPID = pid
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatal("child process did not write pid file")
	}
	if !childGroupAlive(childPID) {
		t.Fatalf("expected process group %d to be alive before signal cleanup", childPID)
	}

	cleanupOnSignal()
	shuttingDown.Store(false)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(-childPID, syscall.SIGKILL)
		t.Fatal("Run did not exit after cleanupOnSignal")
	}
	if childGroupAlive(childPID) {
		_ = syscall.Kill(-childPID, syscall.SIGKILL)
		t.Fatalf("child process group %d survived cleanupOnSignal", childPID)
	}
}

func TestRunWithKillTreeTerminatesDetachedSetsidGrandchildOnExit(t *testing.T) {
	oldGrace := procKillGrace
	oldDelay := procWaitDelay
	procKillGrace = 80 * time.Millisecond
	procWaitDelay = 150 * time.Millisecond
	t.Cleanup(func() {
		procKillGrace = oldGrace
		procWaitDelay = oldDelay
	})

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
	})

	res, err := RunWith(RunOpts{
		Dir:      dir,
		Env:      append(os.Environ(), "KEEL_TEST_PIPE_HELPER=parent", "KEEL_TEST_HOLDER_PID="+pidFile),
		KillTree: true,
	}, exe, "-test.run=^TestHelperDetachedPipeHolder$")
	if err != nil || res.Code != 0 || !strings.Contains(res.Stdout, "PARENT_DONE") {
		t.Fatalf("got err=%v code=%d out=%q", err, res.Code, res.Out)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("grandchild did not write pid: %v", err)
	}
	gpid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || gpid <= 0 {
		t.Fatalf("invalid grandchild pid: %q", string(b))
	}
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) && pidAlive(gpid) {
		time.Sleep(20 * time.Millisecond)
	}
	if pidAlive(gpid) {
		_ = syscall.Kill(-gpid, syscall.SIGKILL)
		t.Fatalf("detached setsid grandchild %d survived KillTree step exit", gpid)
	}
}

func TestCleanupOnSignalRemovesRegisteredTempDirs(t *testing.T) {
	t.Cleanup(func() { shuttingDown.Store(false) })
	dir, err := os.MkdirTemp("", "keel-junit-test-")
	if err != nil {
		t.Fatal(err)
	}
	registerTempDir(dir)
	cleanupOnSignal()
	shuttingDown.Store(false)
	if exists(dir) {
		_ = os.RemoveAll(dir)
		t.Fatalf("registered temp dir %s survived cleanupOnSignal", dir)
	}
}
