// Package keel is the workspace's trusted kernel: it re-derives every claim a
// task card makes from git and from real exit codes instead of believing the
// narrative, the way a proof checker re-checks a proof.
package keel

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
)

// Version is set at release time with -ldflags "-X …/internal/keel.Version=1.2.3".
var Version = "dev"

// BinaryVersion is this binary's release version, or "dev" for a source build.
func BinaryVersion() string {
	if Version != "dev" {
		return releaseOrDev(Version)
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		return releaseOrDev(bi.Main.Version)
	}
	return "dev"
}

var releaseRe = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)$`)

// releaseOrDev: only a clean X.Y.Z is a release. `go build` in a checkout
// stamps pseudo-versions like 0.0.0-20261023111357-0243325c703a+dirty; those
// are source builds and must not be mistaken for a release.
func releaseOrDev(v string) string {
	if m := releaseRe.FindStringSubmatch(v); m != nil {
		return m[1]
	}
	return "dev"
}

// PinVersion is what `init` writes into keel.toml.
func PinVersion() string {
	if v := BinaryVersion(); v != "dev" {
		return v
	}
	return "0.0.0-dev"
}

const usage = `keel — re-derive task-card claims from git and real exit codes

usage: keel [--root DIR] <command> [args]

  init --name N --stack S      turn an empty repository into a keel project
  adopt [--stack S]            bring keel into an existing project (legacy list)
  new <type> <slug> [--light]  open a card from the template
  status [--all] [--worktrees] cards by status, with each active card's handoff;
                               files another worktree changes too
  worktree add <path> [rev] [-b B] [--seed p1,p2 | --no-seed]
                               create a worktree, optionally CoW-cloning configured paths
  worktree clean [--apply] [--delete-branch]
                               list merged, clean worktrees; --apply removes them
  cache status                 show .keel/cache disk usage and retention policy
  cache clean [--apply] [--all] [--max-age D] [--max-size MB]
                               list stale/over-budget cache entries; --apply removes them
  lint [card…]                 card structure, bound checks, finished-card evidence
  freeze-check [card…]         done-definitions unchanged since the freeze point
  verify-red <card> [--at REV] [--repeat N] [--no-green]
                               re-run RED claims and injected faults: red, then green
  audit-red [--retain] [--json]
                               every claim names a retained commit (no test re-run)
  snapshot <path…>             commit HEAD + paths as a retained RED snapshot
  assert-guard [--base B | --card CARD]
                               the diff (from the merge base, or from where the
                               card opened) weakens no test
  gate [--record CARD] [--staged] [--tier T] [--keep-going] [--only a,b]
                               run every gate step, print a receipt; --record
                               binds it to the tested tree and guards the card;
                               --staged tests exactly the index, in a worktree
  replay [card…] [--since REV] [--strict]
                               re-apply every injected fault to HEAD: its tests
                               must still go red
  sync [--remote R] [--push | --fetch]
                               share evidence (refs/keel/*) through a remote
  ci [--base REV] [--no-fetch] judge a pushed branch: fast checks at HEAD, and
                               every card finishing since REV on its own commit
  check-docs                   map size, links, registries, decisions, glossary
  check-boundaries             regex boundary rules
  mutate [--base B]            the configured diff-scoped mutation tool
  hook pre-commit|pre-push|commit-msg F
                               the git hooks
  version
`

// Main runs keel and returns the process exit code: 0 ok, 1 a check failed,
// 2 usage error.
func Main(args []string, stdout, stderr io.Writer) int {
	root := ""
	for len(args) > 0 && strings.HasPrefix(args[0], "--root") {
		if args[0] == "--root" && len(args) > 1 {
			root, args = args[1], args[2:]
		} else if v, ok := strings.CutPrefix(args[0], "--root="); ok {
			root, args = v, args[1:]
		} else {
			break
		}
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	invocation = append([]string{}, args...)
	if root != "" {
		invocation = append([]string{"--root", root}, invocation...)
	}
	cmd, rest := args[0], args[1:]
	if cmd == "version" || cmd == "--version" {
		fmt.Fprintln(stdout, "keel", BinaryVersion())
		return 0
	}
	root = findRoot(root)
	err := dispatch(root, cmd, rest, stdout, stderr)
	if err == nil {
		return 0
	}
	var u *usageErr
	if errors.As(err, &u) {
		fmt.Fprintf(stderr, "keel %s: %s\n", cmd, u.msg)
		return 2
	}
	fmt.Fprintf(stderr, "FAIL  %s\n", err.Error())
	return 1
}

type usageErr struct{ msg string }

func (u *usageErr) Error() string { return u.msg }

func usagef(f string, a ...any) error { return &usageErr{fmt.Sprintf(f, a...)} }

func findRoot(explicit string) string {
	if explicit != "" {
		abs, _ := filepath.Abs(explicit)
		return abs
	}
	if v := os.Getenv("KEEL_ROOT"); v != "" {
		abs, _ := filepath.Abs(v)
		return abs
	}
	wd, _ := os.Getwd()
	if out, ok := Git(wd, "rev-parse", "--show-toplevel"); ok {
		return out
	}
	return wd
}

// parse lets flags and positionals interleave (`verify-red card.md --no-green`).
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usagef("%v", err)
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// loadPinned loads keel.toml and refuses to run with a different release
// than the one the repository pins: results must not depend on which keel
// happens to be on PATH.
func loadPinned(root string, stderr io.Writer) (*Config, error) {
	cfg, err := LoadConfig(root)
	if err != nil {
		return nil, err
	}
	want, have := cfg.Keel.Version, BinaryVersion()
	switch {
	case want == "":
		return nil, failf("keel.toml must pin a release: add\n\n  [keel]\n  version = \"%s\"\n", PinVersion())
	case have == "dev":
		fmt.Fprintf(stderr, "keel: source build; keel.toml pins %s\n", want)
	case have != want:
		// Run the pinned release instead (see toolchain.go); returns only
		// when that is impossible.
		return nil, switchTo(want, have, stderr)
	}
	return cfg, nil
}

func dispatch(root, cmd string, args []string, stdout, stderr io.Writer) error {
	fs := newFlags(cmd, stderr)
	switch cmd {
	case "init":
		name := fs.String("name", "", "project name")
		stack := fs.String("stack", "", "preset: "+strings.Join(presetNames(), ", "))
		if _, err := parse(fs, args); err != nil {
			return err
		}
		if *name == "" || *stack == "" {
			return usagef("--name and --stack are required")
		}
		return Init(root, *name, *stack, stdout)
	case "adopt":
		stack := fs.String("stack", "", "preset used when keel.toml is missing")
		if _, err := parse(fs, args); err != nil {
			return err
		}
		return Adopt(root, *stack, stdout)
	}
	cfg, err := loadPinned(root, stderr)
	if err != nil {
		return err
	}
	switch cmd {
	case "new":
		light := fs.Bool("light", false, "use the light template")
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 2 {
			return usagef("usage: keel new <type> <slug> [--light]")
		}
		return NewCard(root, cfg, pos[0], pos[1], *light, stdout)
	case "status":
		all := fs.Bool("all", false, "include done cards")
		wts := fs.Bool("worktrees", false, "list every worktree: ahead/behind trunk, uncommitted paths, active cards")
		if _, err := parse(fs, args); err != nil {
			return err
		}
		return Status(root, cfg, *all, *wts, stdout)
	case "worktree":
		if len(args) == 0 {
			return usagef("usage: keel worktree add|clean …")
		}
		switch args[0] {
		case "add":
			wfs := newFlags("worktree add", stderr)
			branch := wfs.String("b", "", "create a new branch at the worktree")
			seedFlag := wfs.String("seed", "", "comma-separated repo-relative paths to CoW-clone (overrides [worktree] seed)")
			noSeed := wfs.Bool("no-seed", false, "skip seeding even when [worktree] seed is set")
			pos, err := parse(wfs, args[1:])
			if err != nil {
				return err
			}
			if len(pos) < 1 || len(pos) > 2 {
				return usagef("usage: keel worktree add <path> [rev] [-b BRANCH] [--seed p1,p2 | --no-seed]")
			}
			if *seedFlag != "" && *noSeed {
				return usagef("--seed and --no-seed are exclusive")
			}
			var seeds []string
			for _, s := range strings.Split(*seedFlag, ",") {
				if s = strings.TrimSpace(s); s != "" {
					seeds = append(seeds, s)
				}
			}
			rev := ""
			if len(pos) == 2 {
				rev = pos[1]
			}
			return WorktreeAdd(root, cfg, pos[0], rev, worktreeAddOpts{branch: *branch, seed: seeds, noSeed: *noSeed}, stdout)
		case "clean":
			wfs := newFlags("worktree clean", stderr)
			apply := wfs.Bool("apply", false, "remove merged, clean worktrees and prune missing ones")
			delBranch := wfs.Bool("delete-branch", false, "also delete each removed worktree's merged branch (git branch -d)")
			if _, err := parse(wfs, args[1:]); err != nil {
				return err
			}
			return WorktreeClean(root, cfg, *apply, *delBranch, stdout)
		}
		return usagef("unknown worktree subcommand %q; usage: keel worktree add|clean …", args[0])
	case "cache":
		if len(args) == 0 {
			return usagef("usage: keel cache status|clean …")
		}
		switch args[0] {
		case "status":
			cfs := newFlags("cache status", stderr)
			if _, err := parse(cfs, args[1:]); err != nil {
				return err
			}
			return CacheStatus(root, cfg, stdout)
		case "clean":
			cfs := newFlags("cache clean", stderr)
			apply := cfs.Bool("apply", false, "remove stale or over-budget entries in .keel/cache")
			all := cfs.Bool("all", false, "remove every entry in .keel/cache (ignores keep and budgets)")
			maxAge := cfs.Int("max-age", -1, "override [cache] max_age_days (0 = unlimited)")
			maxSize := cfs.Int("max-size", -1, "override [cache] max_size_mb (0 = unlimited)")
			if _, err := parse(cfs, args[1:]); err != nil {
				return err
			}
			return CacheClean(root, cfg, cacheCleanOpts{
				apply:      *apply,
				all:        *all,
				maxAgeDays: *maxAge,
				maxSizeMB:  *maxSize,
				hasMaxAge:  *maxAge >= 0,
				hasMaxSize: *maxSize >= 0,
			}, stdout)
		}
		return usagef("unknown cache subcommand %q; usage: keel cache status|clean …", args[0])
	case "lint":
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		return Lint(root, cfg, pos, stdout)
	case "freeze-check":
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		return FreezeCheck(root, cfg, pos, stdout)
	case "verify-red":
		at := fs.String("at", "", "revision injected faults apply to (default HEAD)")
		repeat := fs.Int("repeat", 0, "runs per claim; all must agree (default red.repeat)")
		noGreen := fs.Bool("no-green", false, "skip the post-fix green run")
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return usagef("usage: keel verify-red <card>")
		}
		return VerifyRed(root, cfg, pos[0], verifyOpts{at: *at, noGreen: *noGreen, repeat: *repeat}, stdout)
	case "audit-red":
		retain := fs.Bool("retain", false, "retain every claimed commit (all or nothing)")
		asJSON := fs.Bool("json", false, "machine-readable report")
		if _, err := parse(fs, args); err != nil {
			return err
		}
		return AuditRed(root, cfg, *retain, *asJSON, stdout)
	case "snapshot":
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		if len(pos) == 0 {
			return usagef("usage: keel snapshot <path…>")
		}
		return Snapshot(root, cfg, pos, stdout)
	case "assert-guard":
		base := fs.String("base", "", "branch to compare with (default guard.base)")
		card := fs.String("card", "", "compare from this card's anchor instead")
		if _, err := parse(fs, args); err != nil {
			return err
		}
		if *base != "" && *card != "" {
			return usagef("--base and --card are exclusive")
		}
		return AssertGuard(root, cfg, *base, *card, stdout)
	case "gate":
		record := fs.String("record", "", "append the receipt to this card")
		keep := fs.Bool("keep-going", false, "run every step even after a failure")
		only := fs.String("only", "", "comma-separated steps")
		tier := fs.String("tier", "", "also run the steps of this tier")
		staged := fs.Bool("staged", false, "test exactly what is staged, in a throwaway worktree")
		if _, err := parse(fs, args); err != nil {
			return err
		}
		var steps []string
		for _, s := range strings.Split(*only, ",") {
			if s = strings.TrimSpace(s); s != "" {
				steps = append(steps, s)
			}
		}
		return Gate(root, cfg, gateOpts{record: *record, keepGoing: *keep, only: steps, tier: *tier, staged: *staged}, stdout)
	case "replay":
		since := fs.String("since", "", "only cards changed since this revision (a tag or commit)")
		strict := fs.Bool("strict", false, "faults that cannot be replayed fail too")
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		return Replay(root, cfg, pos, replayOpts{since: *since, strict: *strict}, stdout)
	case "sync":
		remote := fs.String("remote", "", "remote to exchange evidence with (default sync.remote, origin)")
		push := fs.Bool("push", false, "only publish and push")
		fetch := fs.Bool("fetch", false, "only fetch")
		if _, err := parse(fs, args); err != nil {
			return err
		}
		return Sync(root, cfg, syncOpts{remote: *remote, push: *push, pull: *fetch}, stdout)
	case "ci":
		base := fs.String("base", "", "first commit not checked (default: merge base with guard.base)")
		noFetch := fs.Bool("no-fetch", false, "do not fetch evidence from sync.remote first")
		if _, err := parse(fs, args); err != nil {
			return err
		}
		return CI(root, cfg, ciOpts{base: *base, noFetch: *noFetch}, stdout)
	case "check-docs":
		return CheckDocs(root, cfg, stdout)
	case "check-boundaries":
		return CheckBoundaries(root, cfg, stdout)
	case "mutate":
		base := fs.String("base", "", "branch to compare with (default guard.base)")
		if _, err := parse(fs, args); err != nil {
			return err
		}
		return Mutate(root, cfg, *base, stdout)
	case "hook":
		if len(args) == 0 {
			return usagef("usage: keel hook pre-commit | pre-push <remote> <url> | commit-msg <file>")
		}
		switch args[0] {
		case "pre-commit":
			// Fast checks only; every one runs so a commit shows all problems at once.
			var failed []string
			for _, step := range []struct {
				name string
				fn   func() error
			}{
				{"lint", func() error { return lint(root, cfg, nil, true, stdout) }},
				{"freeze-check", func() error { return freezeCheck(root, cfg, nil, true, stdout) }},
				{"check-docs", func() error { return CheckDocs(root, cfg, stdout) }},
				{"check-boundaries", func() error { return CheckBoundaries(root, cfg, stdout) }},
				{"assert-guard", func() error { return assertGuard(root, cfg, "", "", true, stdout) }},
			} {
				if err := step.fn(); err != nil {
					fmt.Fprintf(stderr, "FAIL  %s\n", err)
					failed = append(failed, step.name)
				}
			}
			if len(failed) > 0 {
				return failf("pre-commit: %s failed", strings.Join(failed, ", "))
			}
			return nil
		case "pre-push":
			// git passes <remote name> <url>; the refs being pushed on stdin.
			remote := cfg.Sync.Remote
			if len(args) > 1 && args[1] != "" {
				remote = args[1]
			}
			PrePush(root, cfg, remote, os.Stdin, stderr)
			return nil
		case "commit-msg":
			if len(args) != 2 {
				return usagef("usage: keel hook commit-msg <file>")
			}
			return CommitMsg(args[1])
		}
		return usagef("unknown hook %q", args[0])
	}
	return usagef("unknown command; run `keel help`")
}

// RunStreaming runs a long command with live output (mutation tools) in an
// isolated session supervised by keel's signal handler.
func RunStreaming(root string, cmd []string, w io.Writer) (int, error) {
	installSignalCleanup()
	token := nextRunToken()
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Dir, c.Stdout, c.Stderr = root, w, w
	c.Env = withEnvOverride(os.Environ(), runTokenEnv, token)
	configureChildProc(c)
	c.WaitDelay = procWaitDelay
	if err := c.Start(); err != nil {
		return -1, err
	}
	pid := c.Process.Pid
	registerChildToken(pid, token)
	defer unregisterChild(pid)
	err := c.Wait()
	if childGroupAlive(pid) {
		terminateChildGroup(pid, procKillGrace)
	}
	terminateTaggedProcs(token, procKillGrace)
	if c.ProcessState != nil {
		return c.ProcessState.ExitCode(), nil
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return 0, nil
	}
	return -1, err
}
