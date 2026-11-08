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
	if fromIndex {
		return boundTree(root, cfg, treeSource{index: true})
	}
	return boundTree(root, cfg, treeSource{})
}

// boundTreeOf is the bound tree of a commit (or of any tree-ish).
func boundTreeOf(root string, cfg *Config, rev string) (string, error) {
	return boundTree(root, cfg, treeSource{rev: rev})
}

// treeSource: the working tree (zero value), the index, or a revision.
type treeSource struct {
	index bool
	rev   string
}

func boundTree(root string, cfg *Config, src treeSource) (string, error) {
	idx, done, err := tempIndex(root)
	if err != nil {
		return "", err
	}
	defer done()
	env := append(os.Environ(), "GIT_INDEX_FILE="+idx)
	switch {
	case src.rev != "":
		if _, msg, ok := GitIn(root, "", env, "read-tree", src.rev); !ok {
			return "", failf("git read-tree %s failed: %s", src.rev, msg)
		}
	case src.index:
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
	default:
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
	return writeTreeWithout(root, env, drop)
}

// writeTreeWithout removes paths from the index env names and writes it.
func writeTreeWithout(root string, env []string, drop []string) (string, error) {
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

// treeWithout is tree minus paths.
func treeWithout(root, tree string, drop []string) (string, error) {
	if len(drop) == 0 {
		return tree, nil
	}
	idx, done, err := tempIndex(root)
	if err != nil {
		return "", err
	}
	defer done()
	env := append(os.Environ(), "GIT_INDEX_FILE="+idx)
	if _, msg, ok := GitIn(root, "", env, "read-tree", tree); !ok {
		return "", failf("git read-tree failed: %s", msg)
	}
	return writeTreeWithout(root, env, drop)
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
	return []string{fmt.Sprintf("claims never verified: %s; run `keel verify-red %s` (a claim only counts once keel has re-run it; one verified on another machine arrives with `keel sync --fetch`)", strings.Join(missing, ", "), card.Rel)}
}
