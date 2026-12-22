package keel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Fail is a check that did not pass. It prints as FAIL and exits 1.
type Fail struct{ Msg string }

func (f *Fail) Error() string { return f.Msg }

func failf(format string, a ...any) error { return &Fail{fmt.Sprintf(format, a...)} }

// Result of one child process.
type Result struct {
	Code         int  // exit code; -1 when killed by a signal or timed out
	Signaled     bool // killed by a signal (a crash is not a red)
	TimedOut     bool
	IdleTimedOut bool   // true when TimedOut was triggered by output silence
	Out          string // stdout + stderr
	Stdout       string
}

// RunOpts configures one child execution.
type RunOpts struct {
	Ctx         context.Context // optional external cancellation context
	Dir         string
	Env         []string
	Timeout     time.Duration // wall-clock timeout (0 = unlimited)
	IdleTimeout time.Duration // silence timeout across stdout+stderr (0 = unlimited)
	Input       string
	Stream      io.Writer // optional live tee writer for combined stdout+stderr
	// KillTree tags the child with a unique KEEL_RUN_ID token and sweeps both
	// its process group and any setsid/setpgid escaped descendants on timeout,
	// signal, or step exit. Used for gate steps, verify-red, and prepare runs.
	KillTree    bool
	Heartbeat   time.Duration // optional periodic progress callback interval
	OnHeartbeat func(elapsed, idle time.Duration, lastLine string)
}

// Run executes a command in an isolated session (detached from /dev/tty, with
// its own process group) so interactive subshells never hang on terminal input
// and a timeout or interrupt kills the whole descendant tree.
func Run(dir string, env []string, timeout time.Duration, input string, name string, args ...string) (Result, error) {
	return RunWith(RunOpts{Dir: dir, Env: env, Timeout: timeout, Input: input}, name, args...)
}

func withEnvOverride(base []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+val)
}

// RunWith executes a command with full timeout, idle-stall, process-tree
// cleanup, live-stream and heartbeat options.
func RunWith(opts RunOpts, name string, args ...string) (Result, error) {
	installSignalCleanup()
	baseCtx := opts.Ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx := baseCtx
	var cancel context.CancelFunc
	if opts.Timeout > 0 {
		ctx, cancel = context.WithTimeout(baseCtx, opts.Timeout)
		defer cancel()
	}
	cmd := exec.Command(name, args...)
	cmd.Dir = opts.Dir
	token := ""
	if opts.KillTree {
		token = nextRunToken()
		baseEnv := opts.Env
		if baseEnv == nil {
			baseEnv = os.Environ()
		}
		cmd.Env = withEnvOverride(baseEnv, runTokenEnv, token)
	} else if opts.Env != nil {
		cmd.Env = opts.Env
	}
	if opts.Input != "" {
		cmd.Stdin = strings.NewReader(opts.Input)
	}
	// stdout and stderr are copied by two goroutines; the shared combined
	// buffer and optional live log stream must be locked, or interleaved
	// writes are silently lost.
	var stdout, combined bytes.Buffer
	var mu sync.Mutex
	var lastActivity atomic.Int64
	start := time.Now()
	lastActivity.Store(start.UnixNano())
	var lastLine string
	var partial bytes.Buffer
	cmd.Stdout = &lockedWriter{mu: &mu, bufs: []*bytes.Buffer{&stdout, &combined}, stream: opts.Stream, activity: &lastActivity, lastLine: &lastLine, partial: &partial}
	cmd.Stderr = &lockedWriter{mu: &mu, bufs: []*bytes.Buffer{&combined}, stream: opts.Stream, activity: &lastActivity, lastLine: &lastLine, partial: &partial}
	configureChildProc(cmd)
	cmd.WaitDelay = procWaitDelay
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}
	pid := cmd.Process.Pid
	registerChildToken(pid, token)
	defer unregisterChild(pid)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var idleCh chan struct{}
	stopBg := make(chan struct{})
	if opts.IdleTimeout > 0 {
		idleCh = make(chan struct{})
		go func() {
			for {
				elapsed := time.Duration(time.Now().UnixNano() - lastActivity.Load())
				rem := opts.IdleTimeout - elapsed
				if rem <= 0 {
					close(idleCh)
					return
				}
				timer := time.NewTimer(rem)
				select {
				case <-stopBg:
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		}()
	}
	if opts.Heartbeat > 0 && opts.OnHeartbeat != nil {
		go func() {
			ticker := time.NewTicker(opts.Heartbeat)
			defer ticker.Stop()
			for {
				select {
				case <-stopBg:
					return
				case now := <-ticker.C:
					mu.Lock()
					ll := lastLine
					if ll == "" && partial.Len() > 0 {
						ll = strings.TrimSpace(stripANSI(partial.String()))
					}
					mu.Unlock()
					idle := time.Duration(now.UnixNano() - lastActivity.Load())
					if idle < 0 {
						idle = 0
					}
					opts.OnHeartbeat(now.Sub(start), idle, ll)
				}
			}
		}()
	}

	var waitErr error
	timedOut, idleTimedOut, canceled := false, false, false
	select {
	case waitErr = <-done:
		close(stopBg)
		if opts.KillTree {
			if childGroupAlive(pid) {
				terminateChildGroup(pid, procKillGrace)
			}
			terminateTaggedProcs(token, procKillGrace)
		}
	case <-ctx.Done():
		close(stopBg)
		if baseCtx.Err() != nil {
			canceled = true
		} else {
			timedOut = true
		}
		terminateChildGroup(pid, procKillGrace)
		forceKillChildGroup(pid)
		terminateTaggedProcs(token, procKillGrace)
		waitErr = <-done
	case <-idleCh:
		close(stopBg)
		timedOut = true
		idleTimedOut = true
		terminateChildGroup(pid, procKillGrace)
		forceKillChildGroup(pid)
		terminateTaggedProcs(token, procKillGrace)
		waitErr = <-done
	}
	res := Result{Out: combined.String(), Stdout: stdout.String(), TimedOut: timedOut, IdleTimedOut: idleTimedOut}
	if timedOut || canceled {
		res.Code = -1
		if canceled {
			res.Signaled = true
		}
		return res, nil
	}
	if cmd.ProcessState != nil {
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			res.Signaled = true
			res.Code = -1
			return res, nil
		}
		res.Code = cmd.ProcessState.ExitCode()
	}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) && !errors.Is(waitErr, exec.ErrWaitDelay) {
		return res, waitErr
	}
	return res, nil
}

type lockedWriter struct {
	mu       *sync.Mutex
	bufs     []*bytes.Buffer
	stream   io.Writer
	activity *atomic.Int64
	lastLine *string
	partial  *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(p) > 0 && w.activity != nil {
		w.activity.Store(time.Now().UnixNano())
	}
	for _, b := range w.bufs {
		b.Write(p)
	}
	if w.stream != nil {
		_, _ = w.stream.Write(p)
	}
	if w.lastLine != nil && w.partial != nil {
		for _, ch := range p {
			if ch == '\n' || ch == '\r' {
				if line := strings.TrimSpace(stripANSI(w.partial.String())); line != "" {
					*w.lastLine = line
				}
				w.partial.Reset()
			} else if w.partial.Len() < 512 {
				w.partial.WriteByte(ch)
			}
		}
	}
	return len(p), nil
}

// Git runs git in root. Output is trimmed.
func Git(root string, args ...string) (string, bool) {
	r, err := Run(root, nil, 0, "", "git", args...)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(r.Stdout), r.Code == 0
}

func GitIn(root, input string, env []string, args ...string) (string, string, bool) {
	r, err := Run(root, env, 0, input, "git", args...)
	if err != nil {
		return "", err.Error(), false
	}
	return strings.TrimSpace(r.Stdout), strings.TrimSpace(r.Out), r.Code == 0
}

var hexRev = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
var fullSHA = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// ResolveCommit turns an abbreviated commit id (or HEAD) into a full sha.
// Branch and tag names are refused: a claim must name an immutable commit.
func ResolveCommit(root, rev string) (string, bool) {
	if rev != "HEAD" && !hexRev.MatchString(rev) {
		return "", false
	}
	out, ok := Git(root, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if !ok || !fullSHA.MatchString(out) {
		return "", false
	}
	return out, true
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

func stripANSI(s string) string { return ansi.ReplaceAllString(s, "") }

var globCache sync.Map

// globRegexp compiles a path glob. `*` crosses directories (fnmatch
// semantics, which every keel.toml was written against); `**/` also matches
// zero leading directories.
func globRegexp(pat string) *regexp.Regexp {
	if cached, ok := globCache.Load(pat); ok {
		return cached.(*regexp.Regexp)
	}
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		switch {
		case strings.HasPrefix(pat[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case c == '*':
			b.WriteString(".*")
		case c == '?':
			b.WriteString(".")
		case c == '[':
			j := strings.IndexByte(pat[i:], ']')
			if j > 0 {
				b.WriteString(pat[i : i+j+1])
				i += j
			} else {
				b.WriteString(`\[`)
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re := regexp.MustCompile(b.String())
	globCache.Store(pat, re)
	return re
}

func GlobMatch(path string, patterns []string) bool {
	for _, p := range patterns {
		if globRegexp(p).MatchString(path) {
			return true
		}
	}
	return false
}

// TrackedFiles lists tracked and untracked-but-not-ignored files.
func TrackedFiles(root string) []string {
	out, ok := Git(root, "ls-files", "--cached", "--others", "--exclude-standard")
	if !ok {
		return nil
	}
	var files []string
	for _, l := range strings.Split(out, "\n") {
		if l != "" {
			if _, err := os.Stat(filepath.Join(root, l)); err == nil {
				files = append(files, l)
			}
		}
	}
	return files
}

func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func rel(root, path string) string {
	r, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(r)
}

func lines(s string) []string { return strings.Split(s, "\n") }

// samePath: two paths name the same directory (macOS temp paths reach the
// same place through /var and /private/var).
func samePath(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}
