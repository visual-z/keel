package keel

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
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
			case wt.merged:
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
			fmt.Fprintf(w, "  %d worktree(s) are merged and clean; remove one with `git worktree remove <path>` (its .keel/cache goes with it)\n", len(removable))
		}
	}
	if me == nil || me.missing {
		return
	}
	for _, wt := range wts {
		if wt == me || wt.missing || wt.merged {
			continue
		}
		if both := overlaps(cfg, me, wt); len(both) > 0 {
			fmt.Fprintf(w, "overlap: %s also changes %s (%d file(s)); one of you will merge the other's change\n", wt.label(root), firstFive(both), len(both))
		}
	}
}
