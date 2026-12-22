package keel

import (
	"fmt"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"time"
)

const runTokenEnv = "KEEL_RUN_ID"

// Subprocess and worktree lifecycle supervision. Every child runs in its own
// session (pgid == pid, no controlling terminal), so signals sent only to keel
// (an agent cancelling a background task, or a closed PTY sending SIGHUP) do
// not reach the child automatically. Registering every active child, run token,
// throwaway worktree, and temporary directory here ensures an interrupted keel
// terminates its whole descendant tree (including setsid/setpgid escapees) and
// removes temporary directories before exiting.
var (
	procKillGrace = 500 * time.Millisecond
	procWaitDelay = 3 * time.Second

	activeMu     sync.Mutex
	activePIDs   = map[int]string{} // pid -> runToken ("" when tree-tagging is off)
	shuttingDown atomic.Bool
	runTokenSeq  atomic.Uint64

	tempMu   sync.Mutex
	tempDirs = map[string]struct{}{}

	sigOnce   sync.Once
	sigExitFn = os.Exit
)

func nextRunToken() string {
	return fmt.Sprintf("%d-%d-%d", os.Getpid(), runTokenSeq.Add(1), time.Now().UnixNano())
}

func installSignalCleanup() {
	sigOnce.Do(func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, isolationSignals()...)
		go func() {
			sig := <-ch
			cleanupOnSignal()
			sigExitFn(signalExitCode(sig))
		}()
	})
}

func registerChild(pid int) bool {
	return registerChildToken(pid, "")
}

func registerChildToken(pid int, token string) bool {
	activeMu.Lock()
	if shuttingDown.Load() {
		activeMu.Unlock()
		terminateChildGroup(pid, procKillGrace)
		terminateTaggedProcs(token, procKillGrace)
		return false
	}
	activePIDs[pid] = token
	activeMu.Unlock()
	return true
}

func unregisterChild(pid int) {
	activeMu.Lock()
	delete(activePIDs, pid)
	activeMu.Unlock()
}

func registerTempDir(dir string) {
	if dir == "" {
		return
	}
	tempMu.Lock()
	tempDirs[dir] = struct{}{}
	tempMu.Unlock()
}

func unregisterTempDir(dir string) {
	if dir == "" {
		return
	}
	tempMu.Lock()
	delete(tempDirs, dir)
	tempMu.Unlock()
}

func cleanupOnSignal() {
	shuttingDown.Store(true)
	type active struct {
		pid   int
		token string
	}
	activeMu.Lock()
	children := make([]active, 0, len(activePIDs))
	for pid, tok := range activePIDs {
		children = append(children, active{pid: pid, token: tok})
	}
	activeMu.Unlock()

	var wg sync.WaitGroup
	for _, c := range children {
		wg.Add(1)
		go func(p int, tok string) {
			defer wg.Done()
			terminateChildGroup(p, procKillGrace)
			terminateTaggedProcs(tok, procKillGrace)
		}(c.pid, c.token)
	}
	wg.Wait()

	liveMu.Lock()
	for _, w := range live {
		w.remove()
	}
	liveMu.Unlock()

	tempMu.Lock()
	for dir := range tempDirs {
		_ = os.RemoveAll(dir)
	}
	tempDirs = map[string]struct{}{}
	tempMu.Unlock()
}
