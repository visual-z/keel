package keel

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Gate records: a receipt in a card is text anyone can type. A record is a
// commit under refs/keel/gate/ whose tree is exactly what the gate tested and
// whose message is the receipt, the way git-test keys results by tree. A card
// that becomes done must carry a receipt with a record, and the record's tree
// must still be the tree being closed: code edited after the gate makes the
// receipt stale. Cards already done in history are not re-judged.
const gateRefPrefix = "refs/keel/gate/"

var receiptTree = regexp.MustCompile(`(?:^|\s)tree:([0-9a-f]{12,64})\b`)

// unbound: the paths a receipt does not cover. By default markdown outside
// the test paths (cards, closing notes, maps), which the pre-commit hook
// checks on its own, and keel's own scratch directory always.
func unbound(cfg *Config, path string) bool {
	if strings.HasPrefix(path, ".keel/") {
		return true
	}
	pats := cfg.Gate.Unbound
	if pats == nil {
		pats = []string{"**/*.md"}
	}
	scope := append(append([]string{}, cfg.Tests.Paths...), cfg.Tests.InlinePaths...)
	return GlobMatch(path, pats) && !GlobMatch(path, scope)
}

// BoundTree is the tree a receipt is bound to: the working tree (or, in the
// pre-commit hook, the index being committed) without its unbound paths.
func BoundTree(root string, cfg *Config, fromIndex bool) (string, error) {
	idx, done, err := tempIndex(root)
	if err != nil {
		return "", err
	}
	defer done()
	env := append(os.Environ(), "GIT_INDEX_FILE="+idx)
	if fromIndex {
		real, _ := Git(root, "rev-parse", "--git-path", "index")
		if !filepath.IsAbs(real) {
			real = filepath.Join(root, real)
		}
		b, err := os.ReadFile(real)
		if err != nil {
			return "", failf("cannot read the index: %v", err)
		}
		if err := os.WriteFile(idx, b, 0o644); err != nil {
			return "", err
		}
	} else {
		if _, ok := ResolveCommit(root, "HEAD"); ok {
			if _, msg, ok := GitIn(root, "", env, "read-tree", "HEAD"); !ok {
				return "", failf("git read-tree failed: %s", msg)
			}
		}
		if _, msg, ok := GitIn(root, "", env, "add", "-A", "--", "."); !ok {
			return "", failf("git add failed: %s", msg)
		}
	}
	listed, _, _ := GitIn(root, "", env, "-c", "core.quotePath=false", "ls-files")
	var drop []string
	for _, p := range lines(listed) {
		if p != "" && unbound(cfg, p) {
			drop = append(drop, p)
		}
	}
	if len(drop) > 0 {
		if _, msg, ok := GitIn(root, strings.Join(drop, "\x00")+"\x00", env, "update-index", "--force-remove", "-z", "--stdin"); !ok {
			return "", failf("git update-index failed: %s", msg)
		}
	}
	tree, msg, ok := GitIn(root, "", env, "write-tree")
	if !ok {
		return "", failf("git write-tree failed: %s", msg)
	}
	return tree, nil
}

// WriteRecord stores a gate record: a commit of the tested tree (parent
// HEAD) whose message holds the receipt and anything a reader of the
// receipt must also know (flakes, failures the anchor shares).
func WriteRecord(root, tree, receipt string, notes []string) error {
	msg := "keel gate record\n\n" + receipt + "\n"
	if len(notes) > 0 {
		msg += "\n" + strings.Join(notes, "\n") + "\n"
	}
	args := []string{"commit-tree", tree, "-m", msg}
	if head, ok := ResolveCommit(root, "HEAD"); ok {
		args = append(args, "-p", head)
	}
	sha, out, ok := GitIn(root, "", nil, args...)
	if !ok {
		return failf("cannot write the gate record: %s", out)
	}
	if _, out, ok := GitIn(root, "create "+gateRefPrefix+sha+" "+sha+"\n", nil, "update-ref", "--stdin"); !ok {
		return failf("cannot retain the gate record: %s", out)
	}
	return nil
}

// findRecord returns the tree of the record holding exactly this receipt.
func findRecord(root, receipt string) (tree string, ok bool) {
	m := receiptTree.FindStringSubmatch(receipt)
	if m == nil {
		return "", false
	}
	out, _ := Git(root, "for-each-ref", "--format=%(objectname) %(tree)", gateRefPrefix)
	for _, l := range lines(out) {
		f := strings.Fields(l)
		if len(f) != 2 || !strings.HasPrefix(f[1], m[1]) {
			continue
		}
		body, _ := Git(root, "log", "-1", "--format=%B", f[0])
		for _, bl := range lines(body) {
			if strings.TrimSpace(bl) == strings.TrimSpace(receipt) {
				return f[1], true
			}
		}
	}
	return "", false
}

// Finished is a card whose machine evidence is complete: done, or waiting
// only for the author's hand checks.
func finished(status string) bool { return status == "awaiting-author" || status == "done" }

// envGate names the tree a running gate is testing. lint inside the gate
// does not judge closings: they are judged on the commit that makes them,
// and the card being recorded cannot carry the receipt the gate is about to
// write. envRecording lists the cards being recorded (comma-separated).
const (
	envGate      = "KEEL_GATE"
	envRecording = "KEEL_GATE_RECORD"
)

// inGate: this keel runs as a step of a gate over the tree at root.
func inGate(root string) bool {
	g := os.Getenv(envGate)
	return g != "" && samePath(g, root)
}

func recordingNow(root string, card *Card) bool {
	if !inGate(root) {
		return false
	}
	for _, r := range strings.Split(os.Getenv(envRecording), ",") {
		if r != "" && filepath.ToSlash(r) == card.Rel {
			return true
		}
	}
	return false
}

// nextParents are the parents of the commit about to be made: HEAD, and
// during a merge every commit being merged. A conflicted merge finished with
// `git commit` has MERGE_HEAD; in the pre-merge-commit hook of a clean merge
// git has not written it yet and names the merged commits in GITHEAD_<sha>.
func nextParents(root string) []string {
	var out []string
	if h, ok := ResolveCommit(root, "HEAD"); ok {
		out = append(out, h)
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if sha, ok := strings.CutPrefix(k, "GITHEAD_"); ok && hexRev.MatchString(sha) {
			if full, ok := ResolveCommit(root, sha); ok && !contains(out, full) {
				out = append(out, full)
			}
		}
	}
	if p, ok := Git(root, "rev-parse", "--git-path", "MERGE_HEAD"); ok {
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		for _, l := range lines(readFile(p)) {
			if sha, ok := ResolveCommit(root, strings.TrimSpace(l)); ok && !contains(out, sha) {
				out = append(out, sha)
			}
		}
	}
	return out
}

func firstFive(files []string) string {
	if len(files) > 5 {
		return strings.Join(files[:5], ", ") + " …"
	}
	return strings.Join(files, ", ")
}

func lastOK(card *Card) *Receipt {
	var last *Receipt
	for i := range card.Gates {
		if card.Gates[i].Verdict == "ok" {
			last = &card.Gates[i]
		}
	}
	return last
}

// sameEvidence: the claims and the latest passing receipt are unchanged, so
// what was judged when the card first finished still holds.
func sameEvidence(a, b *Card) bool {
	ra, rb := lastOK(a), lastOK(b)
	if (ra == nil) != (rb == nil) || (ra != nil && ra.Rev+ra.Results != rb.Rev+rb.Results) {
		return false
	}
	return strings.Join(claimKeys(a), "\n") == strings.Join(claimKeys(b), "\n")
}

// closingProblems judges a card on the commit where it finishes: it becomes
// awaiting-author or done here, and in no parent of this commit (HEAD, or a
// MERGE_HEAD) was it done, or awaiting-author with the same evidence. Each
// claim is judged once, where it is made: a card closed on a branch is not
// re-judged when the branch is merged, and a card already finished in
// history is not re-judged by later commits.
//
// Judged then: a passing receipt that covers the gate, backed by a record
// whose tree is the tree being finished, and every RED claim and fault
// verified by `verify-red` (a claim nobody re-ran does not count).
func closingProblems(root string, cfg *Config, card *Card, staged bool) []string {
	if !finished(card.Meta["status"]) || inGate(root) {
		return nil
	}
	for _, p := range nextParents(root) {
		old, ok := gitShow(root, p, card.Rel)
		if !ok {
			continue
		}
		prev := ParseCard(old, card.Rel)
		if s := prev.Meta["status"]; s == "done" || (s == "awaiting-author" && sameEvidence(prev, card)) {
			return nil
		}
	}
	probs := unverifiedClaims(root, card)
	last := lastOK(card)
	switch {
	case last == nil && card.Meta["status"] == "done":
		return probs // LintCard reports the missing receipt
	case last == nil:
		return append(probs, "an awaiting-author card needs a `GATE: <rev> ok …` receipt (keel gate --record "+card.Rel+"): only the author's hand checks may be left")
	case card.Meta["status"] != "done" && !ReceiptCovers(last.Results, cfg.ReceiptRuleFor(card)):
		// (a done card's coverage is LintCard's, for every done card)
		return append(probs, "the latest GATE receipt does not show every gate step exiting 0; re-run `keel gate --record "+card.Rel+"`")
	}
	return append(probs, receiptProblems(root, cfg, card, last, staged)...)
}

// receiptProblems: the receipt has a record, and the record's tree is the
// tree being finished.
func receiptProblems(root string, cfg *Config, card *Card, last *Receipt, staged bool) []string {
	line := "GATE: " + last.Rev + " ok" + last.Results
	if !receiptTree.MatchString(last.Results) {
		return []string{"the GATE receipt is not bound to a tested tree (hand-written, or from keel < 1.1); re-run `keel gate --record " + card.Rel + "`"}
	}
	tree, ok := findRecord(root, line)
	if !ok {
		return []string{"the GATE receipt has no record under " + gateRefPrefix + " in this repository: only `keel gate --record` writes one"}
	}
	now, err := BoundTree(root, cfg, staged)
	if err != nil {
		return []string{err.Error()}
	}
	if now != tree {
		// A file that was lying around untracked while the gate ran and is
		// not part of what is closed now (build output, a scratch file) is
		// not a change to the tested code; everything else is.
		out, _ := Git(root, "-c", "core.quotePath=false", "diff", "--name-status", "--no-renames", tree, now)
		var changed, leftOut []string
		for _, l := range lines(out) {
			f := strings.SplitN(l, "\t", 2)
			if len(f) != 2 {
				continue
			}
			_, tracked := Git(root, "cat-file", "-e", "HEAD:"+f[1])
			if f[0] == "D" && !tracked {
				continue
			}
			// In the hook: the gate tested a change this commit does not
			// carry (the path is committed as it is at HEAD). Typically
			// another session's uncommitted work in a shared worktree.
			if _, same := Git(root, "diff", "--cached", "--quiet", "HEAD", "--", f[1]); staged && same {
				leftOut = append(leftOut, f[1])
				continue
			}
			changed = append(changed, f[1])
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
	return nil
}

// Verification records: a RED line or a fault patch is a claim anyone can
// type. `verify-red` re-derives it, and only a card that verified in full
// writes a record under refs/keel/verified/ listing each claim it proved. A
// card finishes only when every claim it makes has such a record, so a RED
// that names a test the commit does not have, or a fault nobody applied,
// cannot reach awaiting-author or done.
const verifiedRefPrefix = "refs/keel/verified/"

// claimKeys identify each claim by what was proved: the resolved commit (or
// the patch's hash), the profile and the filter.
func claimKeys(card *Card) []string {
	return claimKeysIn("", card)
}

func claimKeysIn(root string, card *Card) []string {
	var out []string
	for _, c := range card.Reds {
		rev := c.Revision
		if root != "" {
			if sha, ok := ResolveCommit(root, c.Revision); ok {
				rev = sha
			}
		}
		out = append(out, fmt.Sprintf("RED %s %s %s", orStr(c.Profile, "-"), rev, c.Filter))
	}
	for _, inj := range card.Injects {
		sum := sha256.Sum256([]byte(inj.Patch))
		out = append(out, fmt.Sprintf("INJECT %s %x %s", orStr(inj.Profile, "-"), sum[:8], inj.Filter))
	}
	return out
}

// WriteVerification records the claims a card has just verified.
func WriteVerification(root string, card *Card) error {
	keys := claimKeysIn(root, card)
	if len(keys) == 0 {
		return nil
	}
	msg := "keel verify-red record\n\ncard: " + card.Rel + "\n" + strings.Join(keys, "\n") + "\n"
	empty, out, ok := GitIn(root, "", nil, "hash-object", "-t", "tree", "-w", "--stdin")
	if !ok {
		return failf("cannot write the verification record: %s", out)
	}
	sha, out, ok := GitIn(root, "", nil, "commit-tree", empty, "-m", msg)
	if !ok {
		return failf("cannot write the verification record: %s", out)
	}
	// Named by its own id, so writing the same record twice is a no-op.
	if _, out, ok := GitIn(root, "", nil, "update-ref", verifiedRefPrefix+sha, sha); !ok {
		return failf("cannot retain the verification record: %s", out)
	}
	return nil
}

// verifiedClaims: every claim key any verification record holds.
func verifiedClaims(root string) map[string]bool {
	out, _ := Git(root, "for-each-ref", "--format=%(contents)", verifiedRefPrefix)
	set := map[string]bool{}
	for _, l := range lines(out) {
		if strings.HasPrefix(l, "RED ") || strings.HasPrefix(l, "INJECT ") {
			set[strings.TrimSpace(l)] = true
		}
	}
	return set
}

func unverifiedClaims(root string, card *Card) []string {
	keys := claimKeysIn(root, card)
	if len(keys) == 0 {
		return nil
	}
	done := verifiedClaims(root)
	var missing []string
	for i, k := range keys {
		if done[k] {
			continue
		}
		if i < len(card.Reds) {
			missing = append(missing, fmt.Sprintf("line %d (RED %s)", card.Reds[i].Line, card.Reds[i].Filter))
		} else {
			inj := card.Injects[i-len(card.Reds)]
			missing = append(missing, fmt.Sprintf("line %d (keel-inject %s)", inj.Line, inj.Filter))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("claims never verified: %s; run `keel verify-red %s` (a claim only counts once keel has re-run it)", strings.Join(missing, ", "), card.Rel)}
}
