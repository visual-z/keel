package keel

import (
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"time"
)

// Subprocess and worktree lifecycle supervision. Every child runs in its own
// session (pgid == pid, no controlling terminal), so signals sent only to keel
// (an agent cancelling a background task, or a closed PTY sending SIGHUP) do
// not reach the child automatically. Registering every active child and
// throwaway worktree here ensures an interrupted keel terminates its whole
// descendant process groups and removes temporary worktrees before exiting.
var (
	procKillGrace = 500 * time.Millisecond
	procWaitDelay = 3 * time.Second

	activeMu     sync.Mutex
	activePIDs   = map[int]struct{}{}
	shuttingDown atomic.Bool

	sigOnce   sync.Once
	sigExitFn = os.Exit
)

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
	activeMu.Lock()
	if shuttingDown.Load() {
		activeMu.Unlock()
		terminateChildGroup(pid, procKillGrace)
		return false
	}
	activePIDs[pid] = struct{}{}
	activeMu.Unlock()
	return true
}

func unregisterChild(pid int) {
	activeMu.Lock()
	delete(activePIDs, pid)
	activeMu.Unlock()
}

func cleanupOnSignal() {
	shuttingDown.Store(true)
	activeMu.Lock()
	pids := make([]int, 0, len(activePIDs))
	for pid := range activePIDs {
		pids = append(pids, pid)
	}
	activeMu.Unlock()

	var wg sync.WaitGroup
	for _, pid := range pids {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			terminateChildGroup(p, procKillGrace)
		}(pid)
	}
	wg.Wait()

	liveMu.Lock()
	for _, w := range live {
		w.remove()
	}
	liveMu.Unlock()
}
