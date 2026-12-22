package keel

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// A card is judged once, on the commit where it finishes (see judge). That
// commit is either the one about to be made (the pre-commit hook, lint) or
// one already in history (`keel ci` judging a pushed branch). Both are a
// closingAt, so the hook and CI apply exactly the same rules.
type closingAt struct {
	root    string
	cfg     *Config
	commit  string   // "" for the commit about to be made
	parents []string // its parents (for the commit about to be made: HEAD and any MERGE_HEAD)
	staged  bool     // about to be made from the index (the hook)
	trunk   string   // the trunk a branch is measured from: guard.base, or in CI the --base revision

	tree     string
	treeErr  error
	treeDone bool
	base     string
	baseDone bool
}

// upcoming is the commit about to be made from the index (staged) or, for a
// plain lint, from the working tree.
func upcoming(root string, cfg *Config, staged bool) *closingAt {
	return &closingAt{root: root, cfg: cfg, parents: nextParents(root), staged: staged, trunk: cfg.Guard.Base}
}

// atCommit is a commit already made.
func atCommit(root string, cfg *Config, sha, trunk string) *closingAt {
	out, _ := Git(root, "rev-list", "--parents", "-n", "1", sha)
	f := strings.Fields(out)
	var parents []string
	if len(f) > 1 {
		parents = f[1:]
	}
	return &closingAt{root: root, cfg: cfg, commit: sha, parents: parents, trunk: orStr(trunk, cfg.Guard.Base)}
}

func (at *closingAt) boundTree() (string, error) {
	if !at.treeDone {
		at.treeDone = true
		if at.commit != "" {
			at.tree, at.treeErr = boundTreeOf(at.root, at.cfg, at.commit)
		} else {
			at.tree, at.treeErr = BoundTree(at.root, at.cfg, at.staged)
		}
	}
	return at.tree, at.treeErr
}

// trunkBase: where this commit's branch left trunk. "" when unknown, and
// when the commit about to be made is on trunk itself: there "trunk moved
// since the gate" and "I committed more since the gate" look the same, so
// work on trunk keeps the exact-tree rule. In CI the trunk is the --base
// revision, the trunk as it was before the range: once a branch is merged,
// its commits are on the trunk branch and would be their own merge base.
func (at *closingAt) trunkBase() string {
	if !at.baseDone {
		at.baseDone = true
		rev := orStr(at.commit, "HEAD")
		at.base = mergeBaseOf(at.root, at.trunk, rev)
		if at.commit == "" {
			if head, ok := ResolveCommit(at.root, "HEAD"); ok && head == at.base {
				at.base = ""
			}
		} else if at.base == at.commit {
			at.base = ""
		}
	}
	return at.base
}

// bases: where the tested change and this closing's change start, when the
// branch moved onto a newer trunk in between. ok=false: nothing moved (any
// difference is a real change), or it cannot be told.
func (at *closingAt) bases(rec gateRecord) (recBase, nowBase string, ok bool) {
	nowBase = at.trunkBase()
	recBase = rec.base
	if recBase == "" && !rec.published {
		recBase = mergeBaseOf(at.root, at.trunk, rec.parent)
	}
	if nowBase == "" || recBase == "" || nowBase == recBase {
		return "", "", false
	}
	return recBase, nowBase, true
}

// mergeBaseOf: where rev left trunk (the local branch first, then origin's).
func mergeBaseOf(root, trunk, rev string) string {
	if trunk == "" || rev == "" {
		return ""
	}
	for _, ref := range []string{trunk, "origin/" + trunk} {
		if out, ok := Git(root, "merge-base", ref, rev); ok {
			return out
		}
	}
	return ""
}

// judge decides whether card may finish here: it becomes awaiting-author or
// done at this commit, and in no parent was it done, or awaiting-author with
// the same evidence. Each claim is judged once, where it is made: a card
// closed on a branch is not re-judged when the branch is merged, and a card
// already finished in history is not re-judged by later commits.
//
// Judged then: a passing receipt that covers the gate, backed by a record
// whose tree is the tree being finished (or, after the branch moved onto a
// newer trunk, whose change is the change being finished), and every RED
// claim and fault verified by `verify-red`.
func (at *closingAt) judge(card *Card) []string {
	if !at.finishes(card) {
		return nil
	}
	probs := unverifiedClaims(at.root, card)
	last := lastOK(card)
	switch {
	case last == nil && card.Meta["status"] == "done":
		return probs // LintCard reports the missing receipt
	case last == nil:
		return append(probs, "an awaiting-author card needs a `GATE: <rev> ok …` receipt (keel gate --record "+card.Rel+"): only the author's hand checks may be left")
	case card.Meta["status"] != "done" && !ReceiptCovers(last.Results, at.cfg.ReceiptRuleFor(card)):
		// (a done card's coverage is LintCard's, for every done card)
		return append(probs, "the latest GATE receipt does not show every gate step exiting 0; re-run `keel gate --record "+card.Rel+"`")
	}
	return append(probs, at.receiptProblems(card, last)...)
}

// finishes: card becomes finished at this commit.
func (at *closingAt) finishes(card *Card) bool {
	if !finished(card.Meta["status"]) || (at.commit == "" && inGate(at.root)) {
		return false
	}
	for _, p := range at.parents {
		old, ok := gitShow(at.root, p, card.Rel)
		if !ok {
			continue
		}
		if old == card.Text {
			return false
		}
		prev := ParseCard(old, card.Rel)
		if s := prev.Meta["status"]; s == "done" || (s == "awaiting-author" && sameEvidence(prev, card)) {
			return false
		}
	}
	return true
}

// receiptProblems: the receipt has a record, and the record's tree is the
// tree being finished.
func (at *closingAt) receiptProblems(card *Card, last *Receipt) []string {
	line := "GATE: " + last.Rev + " ok" + last.Results
	if !receiptTree.MatchString(last.Results) {
		return []string{"the GATE receipt is not bound to a tested tree (hand-written, or from keel < 1.1); re-run `keel gate --record " + card.Rel + "`"}
	}
	rec, ok := findRecord(at.root, line)
	if !ok {
		return []string{"the GATE receipt has no record under " + gateRefPrefix + " or " + closedRefPrefix + " in this repository: only `keel gate --record` writes one (a teammate's arrives with `keel sync`)"}
	}
	now, err := at.boundTree()
	if err != nil {
		return []string{err.Error()}
	}
	if now == rec.tree {
		return nil
	}
	changed, leftOut, junk := at.classify(rec, now)
	if len(changed) == 0 && len(leftOut) == 0 {
		return nil
	}
	if at.sameChange(rec, now, junk) {
		return nil
	}
	if !at.cfg.Gate.ExactTree {
		// Name what the branch itself changed, if anything: after a
		// rebase, files from trunk differ from the tested tree too.
		if c, l := at.ownPaths(rec, now, changed), at.ownPaths(rec, now, leftOut); len(c)+len(l) > 0 {
			changed, leftOut = c, l
		}
	}
	var probs []string
	if len(changed) > 0 {
		probs = append(probs, fmt.Sprintf("the GATE receipt is stale: %s changed after the gate ran; re-run `keel gate --record %s`", firstFive(changed), card.Rel))
	}
	if len(leftOut) > 0 {
		probs = append(probs, fmt.Sprintf("the GATE receipt covers a tree this commit is not: the gate also tested uncommitted changes to %s, which this commit leaves out; stage the commit, then `keel gate --staged --record %s` tests exactly what is staged", firstFive(leftOut), card.Rel))
	}
	return probs
}

// classify sorts the paths where the tested tree and this closing differ.
// junk: a file that was lying around untracked while the gate ran and is
// not part of this closing (build output, a scratch file); it is not a
// change to the tested code. Untracked means in neither the commit the gate
// ran on nor this closing's parent: a tracked file that trunk deleted after
// the gate is a real difference, not junk. leftOut (the hook only): the
// gate tested a change this commit does not carry, typically another
// session's uncommitted work in a shared worktree. Everything else changed.
//
// A published record holds no junk: its tree was cleaned when published,
// and it has no parent to tell untracked from tracked, so every path it
// has and the closing lacks is a real difference.
func (at *closingAt) classify(rec gateRecord, now string) (changed, leftOut, junk []string) {
	out, _ := Git(at.root, "-c", "core.quotePath=false", "diff", "--name-status", "--no-renames", rec.tree, now)
	parent := ""
	if len(at.parents) > 0 {
		parent = at.parents[0]
	}
	for _, l := range lines(out) {
		f := strings.SplitN(l, "\t", 2)
		if len(f) != 2 {
			continue
		}
		if f[0] == "D" && !rec.published && !trackedAt(at.root, parent, f[1]) && !trackedAt(at.root, rec.parent, f[1]) {
			junk = append(junk, f[1])
			continue
		}
		if at.staged {
			if _, same := Git(at.root, "diff", "--cached", "--quiet", "HEAD", "--", f[1]); same {
				leftOut = append(leftOut, f[1])
				continue
			}
		}
		changed = append(changed, f[1])
	}
	return changed, leftOut, junk
}

func trackedAt(root, rev, path string) bool {
	if rev == "" {
		return false
	}
	_, ok := Git(root, "cat-file", "-e", rev+":"+path)
	return ok
}

// sameChange: the trees differ only because the branch moved onto a newer
// trunk. The branch's own change (from where it left trunk) is
// identical to the change the gate tested (see changeID), so the receipt still
// speaks for it. A rebase that needed conflicts resolved, or trunk edits
// within a hunk's context, change the patch and need a new gate. With
// gate.exact_tree the trees must be identical.
func (at *closingAt) sameChange(rec gateRecord, now string, junk []string) bool {
	if at.cfg.Gate.ExactTree {
		return false
	}
	recBase, nowBase, ok := at.bases(rec)
	if !ok {
		return false
	}
	recPatch := rec.patch
	if recPatch == "" {
		clean, err := treeWithout(at.root, rec.tree, junk)
		if err != nil {
			return false
		}
		if recPatch = changeID(at.root, at.cfg, recBase, clean); recPatch == "" {
			return false
		}
	}
	return changeID(at.root, at.cfg, nowBase, now) == recPatch
}

// ownPaths narrows the changed paths to those the branch's own change
// touches, as tested or as closed: after a rebase, files that came from
// trunk differ from the tested tree too, and naming them would send the
// reader looking in the wrong place.
func (at *closingAt) ownPaths(rec gateRecord, now string, changed []string) []string {
	recBase, nowBase, ok := at.bases(rec)
	if len(changed) == 0 || !ok {
		return changed
	}
	touched := map[string]bool{}
	for _, d := range [][2]string{{recBase, rec.tree}, {nowBase, now}} {
		out, _ := Git(at.root, "-c", "core.quotePath=false", "diff", "--name-only", "--no-renames", d[0], d[1])
		for _, p := range lines(out) {
			touched[p] = true
		}
	}
	var own []string
	for _, p := range changed {
		if touched[p] {
			own = append(own, p)
		}
	}
	return own
}

// changeID identifies the bound change from base to tree, independent of
// where it lands: the diff with its hunk positions and blob ids left out,
// the way `git cherry` recognises a rebased commit. Unlike `git patch-id`,
// whitespace counts (an indentation edit is a code edit in Python, YAML or
// a Makefile), and binary content is included.
func changeID(root string, cfg *Config, base, tree string) string {
	from, err := boundTreeOf(root, cfg, base)
	if err != nil {
		return ""
	}
	r, err := Run(root, nil, 0, "", "git", "diff", "--binary", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", from, tree)
	if err != nil || r.Code != 0 {
		return ""
	}
	if r.Stdout == "" {
		return "empty"
	}
	h := sha256.New()
	for _, l := range strings.SplitAfter(r.Stdout, "\n") {
		switch {
		case strings.HasPrefix(l, "index "):
			continue // blob ids differ whenever the file around the change does
		case strings.HasPrefix(l, "@@"):
			l = "@@\n" // positions move with trunk; the hunk's lines do not
		}
		h.Write([]byte(l))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ---- records: the local gate record, or its published form

// gateRecord is a record found for a receipt: a local gate record (the
// tested tree, as tested) or a published closing record (see publish.go),
// which carries the base and change id it was judged with.
type gateRecord struct {
	sha, tree, parent string
	published         bool
	base, patch       string
}

// findRecord returns the record holding exactly this receipt: the local
// gate record if this machine ran the gate, else a published one.
func findRecord(root, receipt string) (gateRecord, bool) {
	return findRecordIn(root, receipt, gateRefPrefix, closedRefPrefix)
}

func findRecordIn(root, receipt string, prefixes ...string) (gateRecord, bool) {
	m := receiptTree.FindStringSubmatch(receipt)
	if m == nil {
		return gateRecord{}, false
	}
	want := strings.TrimSpace(receipt)
	for _, prefix := range prefixes {
		out, _ := Git(root, "for-each-ref", "--format=%(objectname) %(tree) %(parent)%00%(contents)%00", prefix)
		for _, chunk := range strings.Split(out, "\x00\n") {
			head, body, _ := strings.Cut(strings.TrimPrefix(chunk, "\n"), "\x00")
			f := strings.Fields(head)
			if len(f) < 2 || !strings.HasPrefix(f[1], m[1]) && prefix == gateRefPrefix {
				continue
			}
			rec := gateRecord{sha: f[0], tree: f[1], published: prefix == closedRefPrefix}
			if len(f) > 2 {
				rec.parent = f[2]
			}
			found := false
			for _, bl := range lines(strings.TrimSuffix(body, "\x00")) {
				bl = strings.TrimSpace(bl)
				switch {
				case bl == want:
					found = true
				case strings.HasPrefix(bl, "base: "):
					rec.base = strings.TrimPrefix(bl, "base: ")
				case strings.HasPrefix(bl, "change: "):
					rec.patch = strings.TrimPrefix(bl, "change: ")
				}
			}
			if found {
				return rec, true
			}
		}
	}
	return gateRecord{}, false
}
