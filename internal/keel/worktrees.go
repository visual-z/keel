package keel

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// Agents working side by side each get a worktree. Nothing in git tells one
// of them what the others are changing, which cards they hold, or which
// worktrees were merged long ago and only hold disk. keel reads that from
// the worktrees themselves: it adds no field to any card and blocks nothing.
// `keel status` names the files the current worktree changes that another
// one changes too (each pair will conflict when both are merged);
// `keel status --worktrees` lists every worktree.

type worktree struct {
	path, branch, head  string
	current, main       bool
	locked, missing     bool
	ahead, behind       int
	dirty               int
	files               map[string]bool // changed since it left trunk, committed or not
	cards               []string        // doing, blocked or awaiting-author there
	countsKnown, merged bool
}

func listWorktrees(root string) []*worktree {
	out, ok := Git(root, "worktree", "list", "--porcelain")
	if !ok {
		return nil
	}
	var all []*worktree
	var cur *worktree
	for _, l := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), " ")
		switch k {
		case "worktree":
			cur = &worktree{path: v}
			cur.main = len(all) == 0
			cur.current = samePath(v, root)
			all = append(all, cur)
		case "HEAD":
			cur.head = v
		case "branch":
			cur.branch = strings.TrimPrefix(v, "refs/heads/")
		case "locked":
			cur.locked = true
		case "prunable":
			cur.missing = true
		}
	}
	return all
}

// inspect fills in what the worktree changes relative to trunk.
func (wt *worktree) inspect(root string, cfg *Config) {
	if fi, err := os.Stat(wt.path); err != nil || !fi.IsDir() {
		wt.missing = true
		return
	}
	wt.files = map[string]bool{}
	if wt.head != "" {
		if mb := mergeBaseOf(root, cfg.Guard.Base, wt.head); mb != "" {
			if out, ok := Git(root, "rev-list", "--left-right", "--count", mb+"..."+wt.head); ok {
				if f := strings.Fields(out); len(f) == 2 {
					wt.ahead, _ = strconv.Atoi(f[1])
					wt.countsKnown = true
				}
			}
			if out, ok := Git(root, "rev-list", "--count", wt.head+".."+cfg.Guard.Base); ok {
				wt.behind, _ = strconv.Atoi(out)
			}
			if wt.ahead > 0 {
				out, _ := Git(root, "-c", "core.quotePath=false", "diff", "--name-only", "--no-renames", mb, wt.head)
				for _, p := range lines(out) {
					wt.files[p] = true
				}
			}
		}
	}
	// -z: raw entries "XY path" (Git() would trim the first one's leading space).
	if r, err := Run(wt.path, nil, 0, "", "git", "status", "--porcelain", "-z", "--no-renames"); err == nil && r.Code == 0 {
		for _, e := range strings.Split(r.Stdout, "\x00") {
			if len(e) > 3 {
				wt.dirty++
				wt.files[strings.TrimSuffix(e[3:], "/")] = true
			}
		}
	}
	// Only the cards this worktree itself changes: the ones every worktree
	// shares with trunk are already in the plain status list.
	for _, p := range CardPaths(wt.path, cfg) {
		if !wt.files[filepath.ToSlash(rel(wt.path, p))] {
			continue
		}
		if c, err := LoadCard(wt.path, p); err == nil {
			if s := c.Meta["status"]; s == "doing" || s == "blocked" || s == "awaiting-author" {
				wt.cards = append(wt.cards, filepath.Base(p)+" ("+s+")")
			}
		}
	}
	wt.merged = !wt.main && !wt.current && wt.countsKnown && wt.ahead == 0 && wt.dirty == 0
}

// overlaps: files both worktrees change, except keel's own scratch space
// and the lockfiles every change touches.
func overlaps(cfg *Config, a, b *worktree) []string {
	var out []string
	for p := range a.files {
		if b.files[p] && !strings.HasPrefix(p, ".keel/") && !contains(cfg.Red.Lockfiles, p) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func (wt *worktree) label(root string) string {
	p, err := filepath.Rel(root, wt.path)
	if err != nil || strings.HasPrefix(p, "../../..") {
		p = wt.path
	}
	if wt.branch != "" {
		return p + " [" + wt.branch + "]"
	}
	return p + " (detached)"
}

// worktreeStatus prints overlaps with the current worktree, and with all
// set every worktree. It prints nothing when there is one worktree, so a
// solo repository's `keel status` is unchanged.
func worktreeStatus(root string, cfg *Config, all bool, w io.Writer) {
	wts := listWorktrees(root)
	if len(wts) < 2 {
		if all {
			fmt.Fprintln(w, "worktrees: only this one")
		}
		return
	}
	var me *worktree
	for _, wt := range wts {
		wt.inspect(root, cfg)
		if wt.current {
			me = wt
		}
	}
	if all {
		fmt.Fprintf(w, "worktrees: %d (ahead/behind %s, uncommitted paths)\n", len(wts), cfg.Guard.Base)
		var removable []string
		for _, wt := range wts {
			mark := " "
			if wt.current {
				mark = "*"
			}
			switch {
			case wt.missing:
				fmt.Fprintf(w, "%s %s: directory missing (`git worktree prune` forgets it)\n", mark, wt.label(root))
				continue
			case wt.merged && !wt.locked:
				removable = append(removable, wt.path)
			}
			state := fmt.Sprintf("+%d -%d, %d uncommitted", wt.ahead, wt.behind, wt.dirty)
			if wt.locked {
				state += ", locked"
			}
			if wt.merged {
				state += ", merged and clean"
			}
			cards := ""
			if len(wt.cards) > 0 {
				cards = ": " + firstFive(wt.cards)
			}
			fmt.Fprintf(w, "%s %s %s%s\n", mark, wt.label(root), state, cards)
		}
		if len(removable) > 0 {
			fmt.Fprintf(w, "  %d worktree(s) are merged and clean; review with `keel worktree clean` or remove with `keel worktree clean --apply`\n", len(removable))
		}
	}
	if me == nil || me.missing {
		return
	}
	var cleanCount int
	for _, wt := range wts {
		if wt.merged && !wt.locked && !wt.missing {
			cleanCount++
		}
		if wt == me || wt.missing || wt.merged {
			continue
		}
		if both := overlaps(cfg, me, wt); len(both) > 0 {
			fmt.Fprintf(w, "overlap: %s also changes %s (%d file(s)); one of you will merge the other's change\n", wt.label(root), firstFive(both), len(both))
		}
	}
	if !all && cleanCount > 0 {
		fmt.Fprintf(w, "worktrees: %d merged and clean; review with `keel worktree clean`\n", cleanCount)
	}
}

// cleanableWorktrees counts secondary worktrees that are merged into trunk,
// clean, and unlocked.
func cleanableWorktrees(root string, cfg *Config) int {
	wts := listWorktrees(root)
	if len(wts) < 2 {
		return 0
	}
	n := 0
	for _, wt := range wts {
		wt.inspect(root, cfg)
		if wt.merged && !wt.locked && !wt.missing {
			n++
		}
	}
	return n
}

func keepReason(wt *worktree) string {
	var reasons []string
	if wt.locked {
		reasons = append(reasons, "locked")
	}
	if !wt.countsKnown {
		reasons = append(reasons, "base unknown")
	}
	if wt.ahead > 0 {
		reasons = append(reasons, fmt.Sprintf("+%d ahead", wt.ahead))
	}
	if wt.dirty > 0 {
		reasons = append(reasons, fmt.Sprintf("%d uncommitted", wt.dirty))
	}
	if len(reasons) == 0 {
		return "active"
	}
	return strings.Join(reasons, ", ")
}

// WorktreeClean lists secondary worktrees that are merged into trunk and clean
// (dry run by default), and with apply removes them via `git worktree remove`
// (never --force) and prunes missing entries. Locked, dirty, unmerged, current,
// and main worktrees are never removed.
func WorktreeClean(root string, cfg *Config, apply, deleteBranch bool, w io.Writer) error {
	wts := listWorktrees(root)
	var removable, missing, kept []*worktree
	for _, wt := range wts {
		wt.inspect(root, cfg)
		if wt.main || wt.current {
			continue
		}
		switch {
		case wt.missing:
			missing = append(missing, wt)
		case wt.merged && !wt.locked:
			removable = append(removable, wt)
		default:
			kept = append(kept, wt)
		}
	}
	if len(removable) == 0 && len(missing) == 0 {
		fmt.Fprintln(w, "worktrees: nothing to clean")
		for _, wt := range kept {
			fmt.Fprintf(w, "keep          %s (%s)\n", wt.label(root), keepReason(wt))
		}
		return nil
	}
	if !apply {
		for _, wt := range removable {
			extra := ""
			if deleteBranch && wt.branch != "" {
				extra = ", delete branch " + wt.branch
			}
			fmt.Fprintf(w, "would remove  %s (merged and clean%s)\n", wt.label(root), extra)
		}
		for _, wt := range missing {
			fmt.Fprintf(w, "would prune   %s (directory missing)\n", wt.label(root))
		}
		for _, wt := range kept {
			fmt.Fprintf(w, "keep          %s (%s)\n", wt.label(root), keepReason(wt))
		}
		cmd := "keel worktree clean --apply"
		if deleteBranch {
			cmd += " --delete-branch"
		}
		fmt.Fprintf(w, "dry run — nothing removed; run `%s` to apply\n", cmd)
		return nil
	}
	for _, wt := range kept {
		fmt.Fprintf(w, "keep          %s (%s)\n", wt.label(root), keepReason(wt))
	}
	var errs []string
	for _, wt := range removable {
		if _, out, ok := GitIn(root, "", nil, "worktree", "remove", wt.path); !ok {
			errs = append(errs, fmt.Sprintf("%s: %s", wt.label(root), strings.TrimSpace(out)))
			continue
		}
		fmt.Fprintf(w, "removed       %s\n", wt.label(root))
		if deleteBranch && wt.branch != "" {
			if _, out, ok := GitIn(root, "", nil, "branch", "-d", wt.branch); ok {
				fmt.Fprintf(w, "deleted       branch %s\n", wt.branch)
			} else {
				fmt.Fprintf(w, "kept          branch %s (%s)\n", wt.branch, strings.TrimSpace(out))
			}
		}
	}
	if len(missing) > 0 {
		if _, out, ok := GitIn(root, "", nil, "worktree", "prune"); !ok {
			errs = append(errs, fmt.Sprintf("prune: %s", strings.TrimSpace(out)))
		} else {
			fmt.Fprintf(w, "pruned        %d missing worktree(s)\n", len(missing))
		}
	}
	if len(errs) > 0 {
		return failf("worktree clean: %s", strings.Join(errs, "; "))
	}
	return nil
}

type worktreeAddOpts struct {
	branch string
	seed   []string
	noSeed bool
}

// WorktreeAdd creates a git worktree and optionally seeds configured paths
// from the current worktree using copy-on-write cloning (APFS clonefile on
// macOS, reflink on Linux). It never falls back to a full byte copy so it
// cannot silently multiply disk usage on filesystems without CoW support.
func WorktreeAdd(root string, cfg *Config, path, rev string, o worktreeAddOpts, w io.Writer) error {
	var seeds []string
	if !o.noSeed {
		raw := cfg.Worktree.Seed
		if len(o.seed) > 0 {
			raw = o.seed
		}
		for _, relPath := range raw {
			clean := filepath.Clean(relPath)
			if clean == "." || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
				return failf("worktree add: seed path %q must be relative to the repository root", relPath)
			}
			seeds = append(seeds, clean)
		}
	}
	dstPath := path
	if !filepath.IsAbs(dstPath) {
		dstPath = filepath.Join(root, dstPath)
	}
	gitArgs := []string{"worktree", "add"}
	if o.branch != "" {
		gitArgs = append(gitArgs, "-b", o.branch)
	}
	gitArgs = append(gitArgs, dstPath)
	if rev != "" {
		gitArgs = append(gitArgs, rev)
	}
	if _, out, ok := GitIn(root, "", nil, gitArgs...); !ok {
		return failf("worktree add: %s", strings.TrimSpace(out))
	}
	fmt.Fprintf(w, "created       %s\n", path)
	for _, clean := range seeds {
		src := filepath.Join(root, clean)
		dst := filepath.Join(dstPath, clean)
		if !exists(src) {
			fmt.Fprintf(w, "skip seed     %s (not present in source worktree)\n", clean)
			continue
		}
		if exists(dst) {
			fmt.Fprintf(w, "skip seed     %s (already exists in new worktree)\n", clean)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			fmt.Fprintf(w, "skip seed     %s (%v)\n", clean, err)
			continue
		}
		if err := cloneCoW(src, dst); err != nil {
			_ = os.RemoveAll(dst)
			fmt.Fprintf(w, "skip seed     %s (%v)\n", clean, err)
			continue
		}
		fmt.Fprintf(w, "seeded        %s (copy-on-write)\n", clean)
	}
	return nil
}

func cloneCoW(src, dst string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("cp", "-c", "-R", src, dst)
	case "linux":
		cmd = exec.Command("cp", "--reflink=always", "-a", src, dst)
	default:
		return fmt.Errorf("copy-on-write clone is not supported on %s", runtime.GOOS)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("copy-on-write clone unavailable: %s", msg)
	}
	return nil
}
