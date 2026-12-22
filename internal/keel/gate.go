package keel

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var gateHeartbeatInterval = 30 * time.Second

type gateOpts struct {
	record    string
	keepGoing bool
	only      []string
	tier      string
	staged    bool
}

// preflight: keel's own checks are fast and need no build, so they run
// before the project's steps however keel.toml orders them. A malformed card
// fails in a second, not after the test suite. The receipt keeps the
// configured order.
var preflightCmds = []string{"lint", "freeze-check", "check-docs", "check-boundaries", "assert-guard"}

func isPreflight(step GateStep) bool {
	return len(step.Cmd) > 1 && filepath.Base(step.Cmd[0]) == "keel" && contains(preflightCmds, step.Cmd[1])
}

// runOrder: the indexes of the steps in the order they run.
func runOrder(steps []GateStep) []int {
	var first, rest []int
	for i, s := range steps {
		if isPreflight(s) {
			first = append(first, i)
		} else {
			rest = append(rest, i)
		}
	}
	return append(first, rest...)
}

// stepWaves groups consecutive parallelisable steps into concurrent waves:
// leading preflight steps always form one read-only wave, and consecutive
// project steps marked `parallel = true` form waves separated by sequential
// barriers.
func stepWaves(steps []GateStep, order []int) [][]int {
	var waves [][]int
	for pos := 0; pos < len(order); {
		idx := order[pos]
		if isPreflight(steps[idx]) {
			wave := []int{idx}
			pos++
			for pos < len(order) && isPreflight(steps[order[pos]]) {
				wave = append(wave, order[pos])
				pos++
			}
			waves = append(waves, wave)
			continue
		}
		if steps[idx].Parallel {
			wave := []int{idx}
			pos++
			for pos < len(order) && !isPreflight(steps[order[pos]]) && steps[order[pos]].Parallel {
				wave = append(wave, order[pos])
				pos++
			}
			waves = append(waves, wave)
			continue
		}
		waves = append(waves, []int{idx})
		pos++
	}
	return waves
}

// linkAll: a worktree that runs the whole gate needs every profile's linked
// dependencies, not only the default runner's. Links are relative to the
// repository root (`link = ["web/node_modules"]`).
func linkAll(cfg *Config) RedConfig {
	red := cfg.Red
	links := append([]string{}, red.Link...)
	for _, p := range cfg.Red.Profile {
		for _, l := range p.Link {
			if !contains(links, l) {
				links = append(links, l)
			}
		}
	}
	red.Link = links
	return red
}

// stagedWorktree checks out exactly what is staged, as a throwaway commit
// on HEAD, so the gate tests the commit about to be made and nothing else
// in the working tree: another session's uncommitted files neither help the
// tests pass nor make the receipt stale. Nothing in the working tree or the
// index is stashed or touched.
func stagedWorktree(root string, cfg *Config) (*Worktree, error) {
	tree, msg, ok := GitIn(root, "", nil, "write-tree")
	if !ok {
		return nil, failf("cannot write the index as a tree (unresolved conflicts?): %s", msg)
	}
	args := []string{"commit-tree", tree, "-m", "keel: staged tree under test"}
	if head, ok := ResolveCommit(root, "HEAD"); ok {
		args = append(args, "-p", head)
	}
	sha, msg, ok := GitIn(root, "", nil, args...)
	if !ok {
		return nil, failf("commit-tree failed: %s", msg)
	}
	return NewWorktree(root, sha, linkAll(cfg))
}

// Gate runs every configured step, reads each exit code directly, parses
// test counts where a runner is declared (a test step that runs nothing is
// not green) and prints a one-line receipt. Full output goes to .keel/logs.
//
// With --record the receipt is also written into the card, backed by a
// record of the tested tree (see record.go), and the card's whole work is
// guarded from its anchor. Only a passing gate is recorded.
func Gate(root string, cfg *Config, o gateOpts, w io.Writer) error {
	if len(cfg.Gate.Step) == 0 {
		return failf("keel.toml has no [[gate.step]]; a gate with nothing in it passes vacuously")
	}
	if len(o.only) > 0 && o.record != "" {
		return failf("--record needs the full gate: a run restricted with --only is not a completion receipt")
	}
	if o.tier != "" && !contains(cfg.Tiers(), o.tier) {
		return usagef("unknown tier `%s`; declared: %s", o.tier, orStr(strings.Join(cfg.Tiers(), ", "), "none"))
	}
	var card *Card
	anchor := ""
	if o.record != "" {
		c, err := LoadCard(root, o.record)
		if err != nil {
			return err
		}
		card = c
		sha, _, ok, err := CardAnchor(root, card)
		if err != nil {
			return err
		}
		if ok {
			anchor = sha
		}
		if missing := missingTiers(cfg, card, o.tier); len(missing) > 0 {
			return failf("%s asks for the `%s` tier; run `keel gate --tier %s --record %s`", card.Rel, missing[0], missing[0], o.record)
		}
	}
	tested, err := BoundTree(root, cfg, o.staged)
	if err != nil {
		return err
	}
	tree := root
	if o.staged {
		wt, err := stagedWorktree(root, cfg)
		if err != nil {
			return err
		}
		defer wt.Close()
		tree = wt.Path
		fmt.Fprintf(w, "gate  testing the staged tree %s in %s\n", tested[:12], wt.Path)
	}
	recording := ""
	if card != nil {
		recording = card.Rel
	}
	logs := filepath.Join(root, ".keel", "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		return err
	}
	pruneLogs(logs, maxGateLogs)
	autoPruneCache(root, cfg, w)
	// The pid keeps two gates started in the same second in one worktree
	// (two sessions, or --staged beside a plain run) from sharing logs.
	stamp := fmt.Sprintf("%s-%d", time.Now().Format("20060102-150405"), os.Getpid())
	var selected []int
	for _, i := range runOrder(cfg.Gate.Step) {
		step := cfg.Gate.Step[i]
		if step.Tier != "" && step.Tier != o.tier {
			continue
		}
		if len(o.only) > 0 && !contains(o.only, step.Name) {
			continue
		}
		if len(step.Cmd) == 0 {
			return failf("gate step `%s` has no cmd", step.Name)
		}
		selected = append(selected, i)
	}
	var notes []string
	results := make([]string, len(cfg.Gate.Step))
	ok := true
	var outMu sync.Mutex
	writeOut := func(format string, a ...any) {
		outMu.Lock()
		defer outMu.Unlock()
		fmt.Fprintf(w, format, a...)
	}
	execOne := func(ctx context.Context, i int) (string, []string, bool, error) {
		step := cfg.Gate.Step[i]
		var stepNotes []string
		writeOut("gate  %-12s %s\n", step.Name, strings.Join(step.Cmd, " "))
		start := time.Now()
		logPath := filepath.Join(logs, stamp+"-"+step.Name+".log")
		hb := func(elapsed, idle time.Duration, lastLine string) {
			msg := fmt.Sprintf("      ... %-12s running %s (last output %s ago)", step.Name, formatAge(elapsed), formatAge(idle))
			if lastLine != "" {
				if len(lastLine) > 100 {
					lastLine = lastLine[:100] + "…"
				}
				msg += ": " + lastLine
			}
			writeOut("%s\n", msg)
		}
		sr, err := runStep(ctx, root, cfg, tree, step, logPath, recording, hb)
		if err != nil {
			return "", nil, false, err
		}
		if ctx.Err() != nil && sr.canceled {
			return "", nil, false, nil
		}
		code, extra, failed := sr.code, sr.extra, sr.failed
		if sr.timeoutTail != "" {
			writeOut("%s\n", sr.timeoutTail)
		}
		if code != 0 && len(failed) > 0 {
			writeOut("      failed: %s\n", strings.Join(failed, "; "))
		}
		if code != 0 && step.Retries > 0 && len(failed) > 0 && len(failed) <= step.MaxFlaky {
			var retryBuf bytes.Buffer
			flaky, err := retryFailed(root, cfg, tree, step, failed, sr.retryTargets, logPath, &retryBuf)
			if retryBuf.Len() > 0 {
				writeOut("%s", retryBuf.String())
			}
			if err != nil {
				return "", nil, false, err
			}
			if len(flaky) == len(failed) {
				code = 0
				extra = strings.TrimSuffix(extra, "]")
				extra = regexp.MustCompile(`/\d+f`).ReplaceAllString(extra, "/0f") + fmt.Sprintf("/%dflaky]", len(flaky))
				for _, f := range flaky {
					stepNotes = append(stepNotes, fmt.Sprintf("flaky: %s: %s (failed in the full run, passed alone %d time(s))", step.Name, f, step.Retries))
				}
			}
		}
		result := fmt.Sprintf("%s=%d%s", step.Name, code, extra)
		if code != 0 && step.External && anchor != "" {
			wt, err := NewWorktree(root, anchor, cfg.Red)
			if err != nil {
				return "", nil, false, err
			}
			baseRun, err := runStep(context.Background(), root, cfg, wt.Path, step, logPath+".base", recording, nil)
			wt.Close()
			if err != nil {
				return "", nil, false, err
			}
			base := baseRun.code
			if base != 0 {
				writeOut("      the card's anchor %s fails this step too (exit %d): not caused by this card\n", anchor[:12], base)
				result += "(base)"
				stepNotes = append(stepNotes, fmt.Sprintf("external: %s exits %d here and %d at the anchor %s", step.Name, code, base, anchor[:12]))
				code = 0
			}
		}
		writeOut("      %-12s exit %d %s %.1fs  log: %s\n", step.Name, code, extra, time.Since(start).Seconds(), rel(root, logPath))
		return result, stepNotes, code == 0, nil
	}
	for _, wave := range stepWaves(cfg.Gate.Step, selected) {
		if len(wave) == 1 {
			res, stepNotes, passed, err := execOne(context.Background(), wave[0])
			if err != nil {
				return err
			}
			results[wave[0]] = res
			notes = append(notes, stepNotes...)
			if !passed {
				ok = false
				if !o.keepGoing {
					break
				}
			}
			continue
		}
		waveCtx, cancelWave := context.WithCancel(context.Background())
		type waveOut struct {
			idx    int
			result string
			notes  []string
			passed bool
			err    error
		}
		outs := make([]waveOut, len(wave))
		var wg sync.WaitGroup
		for pos, stepIdx := range wave {
			wg.Add(1)
			go func(slot, idx int) {
				defer wg.Done()
				res, stepNotes, passed, err := execOne(waveCtx, idx)
				outs[slot] = waveOut{idx: idx, result: res, notes: stepNotes, passed: passed, err: err}
				if (err != nil || !passed) && !o.keepGoing {
					cancelWave()
				}
			}(pos, stepIdx)
		}
		wg.Wait()
		cancelWave()
		waveFailed := false
		for _, wo := range outs {
			if wo.err != nil {
				return wo.err
			}
			if wo.result != "" {
				results[wo.idx] = wo.result
			}
			notes = append(notes, wo.notes...)
			if !wo.passed {
				waveFailed = true
			}
		}
		if waveFailed {
			ok = false
			if !o.keepGoing {
				break
			}
		}
	}
	var ran []string
	for _, r := range results {
		if r != "" {
			ran = append(ran, r)
		}
	}
	results = ran
	if card != nil && (ok || o.keepGoing) {
		// The card's whole work, not only what is uncommitted: from its anchor.
		var buf bytes.Buffer
		guardCard := ""
		if anchor != "" {
			guardCard = o.record
		}
		gerr := assertGuard(root, cfg, "", guardCard, o.staged, &buf)
		fmt.Fprintf(w, "gate  %-12s %s\n", "guard", strings.TrimSpace(buf.String()))
		code := 0
		if gerr != nil {
			code = 1
			ok = false
			fmt.Fprintf(w, "      %s\n", gerr)
		}
		results = append(results, fmt.Sprintf("guard=%d", code))
	}
	verdict := "fail"
	if ok {
		verdict = "ok"
	}
	receipt := fmt.Sprintf("GATE: %s %s tree:%s %s (%s)", HeadLabel(root), verdict, tested[:12], strings.Join(results, " "), time.Now().Format("2006-01-02"))
	fmt.Fprintln(w, receipt)
	for _, n := range notes {
		fmt.Fprintln(w, "      "+n)
	}
	if !ok {
		if o.record != "" {
			fmt.Fprintln(w, "not recorded: only a passing gate is a completion receipt")
		}
		return failf("gate failed")
	}
	if o.record != "" {
		after, err := BoundTree(root, cfg, o.staged)
		if err != nil {
			return err
		}
		if after != tested {
			return failf("the tree changed while the gate ran (%s → %s); nothing recorded, run it again", tested[:12], after[:12])
		}
		if err := WriteRecord(root, tested, receipt, notes); err != nil {
			return err
		}
		if err := recordReceipt(root, o.record, receipt); err != nil {
			return err
		}
		fmt.Fprintf(w, "recorded in %s\n", o.record)
	}
	return nil
}

// missingTiers: the tiers a card asks for (`gate: release`) that this run
// does not include.
func missingTiers(cfg *Config, card *Card, tier string) []string {
	var out []string
	for _, t := range cardTiers(card) {
		if t != tier {
			out = append(out, t)
		}
	}
	return out
}

func cardTiers(card *Card) []string {
	var out []string
	for _, t := range strings.FieldsFunc(card.Meta["gate"], func(r rune) bool { return r == ',' || r == ' ' }) {
		out = append(out, t)
	}
	return out
}

type stepOutcome struct {
	code         int
	extra        string
	failed       []string
	retryTargets map[string]string
	timeoutTail  string
	canceled     bool
}

// runStep runs one gate step in tree, streams output live to logPath so an
// observer or a killed run still has every line up to the stall, and returns
// its effective exit code, count annotation and failed test names.
//
// keel itself, run as a step, learns from the environment that it is inside
// a gate over tree, and which card is being recorded (see envGate).
func runStep(ctx context.Context, root string, cfg *Config, tree string, step GateStep, logPath, recording string, onHeartbeat func(elapsed, idle time.Duration, lastLine string)) (stepOutcome, error) {
	junitDir, _ := os.MkdirTemp("", "keel-junit-")
	registerTempDir(junitDir)
	defer func() {
		unregisterTempDir(junitDir)
		_ = os.RemoveAll(junitDir)
	}()
	junit := filepath.Join(junitDir, "report.xml")
	cache := cacheDirOf(root)
	cmd := make([]string, len(step.Cmd))
	for i, a := range step.Cmd {
		if strings.Contains(a, "{cache}") {
			_ = os.MkdirAll(cache, 0o755)
		}
		cmd[i] = strings.NewReplacer("{junit}", junit, "{cache}", cache).Replace(a)
	}
	logFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	var stream io.Writer
	if logFile != nil {
		stream = logFile
	}
	isolated := filepath.Clean(tree) != filepath.Clean(root)
	env := append(TestEnv(root, cfg.Red, isolated, junit), envGate+"="+tree, envRecording+"="+recording)
	res, err := RunWith(RunOpts{
		Ctx:         ctx,
		Dir:         filepath.Join(tree, orStr(step.Cwd, ".")),
		Env:         env,
		Timeout:     time.Duration(step.TimeoutS) * time.Second,
		IdleTimeout: time.Duration(step.IdleTimeoutS) * time.Second,
		Stream:      stream,
		KillTree:    true,
		Heartbeat:   gateHeartbeatInterval,
		OnHeartbeat: onHeartbeat,
	}, cmd[0], cmd[1:]...)
	if ctx.Err() != nil && res.Signaled {
		if logFile != nil {
			_, _ = logFile.WriteString("\nkeel: canceled after sibling step failed\n")
			_ = logFile.Close()
		}
		return stepOutcome{code: -1, canceled: true}, nil
	}
	code := res.Code
	switch {
	case err != nil:
		code = 127
		res.Out = err.Error()
		if logFile != nil {
			_, _ = logFile.WriteString(res.Out + "\n")
		}
	case res.TimedOut:
		code = 124
		reason := fmt.Sprintf("timed out after %ds", step.TimeoutS)
		if res.IdleTimedOut {
			reason = fmt.Sprintf("timed out: no output for %ds", step.IdleTimeoutS)
		}
		if logFile != nil {
			_, _ = logFile.WriteString("\nkeel: " + reason + "\n")
			_ = logFile.Close()
		}
		return stepOutcome{code: code, extra: "[" + reason + "]", timeoutTail: tail(res.Out, 8)}, nil
	}
	if logFile != nil {
		_ = logFile.Close()
	}
	if step.Runner == "" || err != nil {
		return stepOutcome{code: code}, nil
	}
	s, serr := summarize(cfg.Red, step.Runner, res.Out, junit)
	if serr != nil {
		return stepOutcome{}, serr
	}
	skip := ""
	if s.Skipped > 0 {
		skip = fmt.Sprintf("/%dskip", s.Skipped)
	}
	extra := fmt.Sprintf("[%dp/%df%s]", s.Selected-s.Failed, s.Failed, skip)
	switch {
	case s.Invalid != "":
		if code == 0 {
			code = 1
		}
		return stepOutcome{code: code, extra: "[" + s.Invalid + "]"}, nil
	case s.Selected == 0:
		if code == 0 {
			code = 1
		}
		return stepOutcome{code: code, extra: "[0 tests: a test step that runs nothing is not green]"}, nil
	}
	// Names are only trusted when they account for every failure: a failure
	// keel cannot name is not one it may retry away.
	if len(s.FailedNames) != s.Failed || !redExitOK(RedConfig{Runner: step.Runner}, code) {
		return stepOutcome{code: code, extra: extra}, nil
	}
	return stepOutcome{code: code, extra: extra, failed: s.FailedNames, retryTargets: s.RetryTargets}, nil
}

// retryFailed re-runs each failed test alone, step.Retries times, with the
// step's [red] profile. A test is a flake only if every lone run passes; one
// that fails alone too is a real failure. Returns the flakes.
func retryFailed(root string, cfg *Config, tree string, step GateStep, names []string, targets map[string]string, logPath string, w io.Writer) ([]string, error) {
	red, err := cfg.RedFor(step.Profile)
	if err != nil {
		return nil, err
	}
	logFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if logFile != nil {
		defer logFile.Close()
	}
	var stream io.Writer
	if logFile != nil {
		stream = logFile
	}
	var flaky []string
	for _, name := range names {
		filter := retryFilter(red, name, targets[name])
		green := 0
		for n := 0; n < step.Retries; n++ {
			if logFile != nil {
				_, _ = fmt.Fprintf(logFile, "\n--- keel retry %s (%d/%d): %s ---\n", name, n+1, step.Retries, filter)
			}
			out, err := RunFilterStream(root, red, tree, filter, stream)
			if err != nil {
				return nil, err
			}
			if RequireGreen(out, "retry") != nil {
				break
			}
			green++
		}
		if green == step.Retries {
			flaky = append(flaky, name)
			fmt.Fprintf(w, "      retry %s: passed alone %d/%d: a flake\n", name, green, step.Retries)
		} else {
			fmt.Fprintf(w, "      retry %s: failed alone (%d/%d passed): a real failure\n", name, green, step.Retries)
		}
	}
	return flaky, nil
}

var safeShellWord = regexp.MustCompile(`^[A-Za-z0-9_.:/-]+$`)

func shellQuote(s string) string {
	if safeShellWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// retryFilter turns a failed test's name into a filter that selects it in
// the [red] command: bun's -t and go's -run are regular expressions; cargo's
// `to rerun pass` target narrows workspace runs to the failing binary with --exact.
func retryFilter(red RedConfig, name, target string) string {
	args := false
	for _, a := range red.Command {
		if a == "{args}" {
			args = true
		}
	}
	switch red.Runner {
	case "cargo":
		if args && !contains(red.Command, "--") && len(red.Command) > 0 && filepath.Base(red.Command[0]) == "cargo" {
			q := shellQuote(name)
			if target != "" {
				return target + " -- --exact " + q
			}
			return "-- --exact " + q
		}
	case "bun":
		parts := strings.Split(name, " > ")
		return regexp.QuoteMeta(parts[len(parts)-1])
	case "go-json":
		pkg, test, _ := strings.Cut(name, " ")
		var levels []string
		for _, l := range strings.Split(test, "/") {
			levels = append(levels, "^"+regexp.QuoteMeta(l)+"$")
		}
		run := strings.Join(levels, "/")
		if args {
			return "-run '" + run + "' " + pkg
		}
		return run
	}
	return name
}

// recordReceipt appends the receipt to the card's `## 证据` section.
func recordReceipt(root, card, line string) error {
	p := card
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return failf("%s does not exist", card)
	}
	ls := lines(strings.TrimRight(string(b), "\n"))
	idx := -1
	for i, l := range ls {
		if strings.HasPrefix(l, "## 证据") {
			idx = i
			break
		}
	}
	if idx < 0 {
		ls = append(ls, "", "## 证据", "")
		idx = len(ls) - 2
	}
	end := len(ls)
	for j := idx + 1; j < len(ls); j++ {
		if strings.HasPrefix(ls[j], "## ") {
			end = j
			break
		}
	}
	body := append([]string{}, ls[idx+1:end]...)
	for len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "" {
		body = body[:len(body)-1]
	}
	for len(body) > 0 && strings.TrimSpace(body[0]) == "" {
		body = body[1:]
	}
	out := append(append([]string{}, ls[:idx+1]...), "")
	out = append(out, body...)
	out = append(out, line)
	if rest := ls[end:]; len(rest) > 0 {
		out = append(out, "")
		out = append(out, rest...)
	}
	return os.WriteFile(p, []byte(strings.Join(out, "\n")+"\n"), 0o644)
}

// maxGateLogs caps .keel/logs so long-lived repositories do not accumulate
// hundreds of megabytes of old gate logs.
const maxGateLogs = 100

// pruneLogs keeps the newest `keep` .log files in dir (names start with
// YYYYMMDD-HHMMSS, so lexical order is chronological).
func pruneLogs(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".log") {
			names = append(names, e.Name())
		}
	}
	if len(names) <= keep {
		return
	}
	sort.Strings(names)
	for _, name := range names[:len(names)-keep] {
		_ = os.Remove(filepath.Join(dir, name))
	}
}
