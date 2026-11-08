package keel

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// Sharing evidence. Every record keel writes is a ref under refs/keel/, and
// git pushes and fetches only branches and tags unless told otherwise, so a
// teammate's clone and CI used to see none of it. `keel sync` (and, for what
// is being pushed, the pre-push hook) exchanges it through a remote, the way
// git-appraise and beads exchange their refs: explicitly, never by changing
// the remote's default refspecs, so an ordinary fetch stays as cheap as it
// was.
//
// What is shared is chosen so that nothing leaves the machine that is not
// already part of the project's history:
//   - verification records (refs/keel/verified/): an empty tree and the
//     claims proved;
//   - retained RED commits and fault origins: commits of project code;
//   - closing records (refs/keel/closed/): one per card closing being
//     pushed, holding the tested tree *without* the files that were only
//     lying around untracked while the gate ran (build output, scratch
//     files). The local gate records keep the tree exactly as tested and
//     are never pushed.
//
// Every shared ref is named by its content (a commit id or a patch hash),
// so teammates never write the same name with different meanings and no
// sync needs a merge. The one exception is a fault origin, named by its
// patch: an earlier origin wins, and a differing one is left alone.
const closedRefPrefix = "refs/keel/closed/"

// sharedPrefixes are the namespaces sync exchanges (never refs/keel/gate/).
func sharedPrefixes(cfg *Config) []string {
	set := []string{closedRefPrefix, verifiedRefPrefix, faultRefPrefix, cfg.Red.RefPrefix}
	for _, p := range cfg.Red.Profile {
		if p.RefPrefix != "" && !contains(set, p.RefPrefix) {
			set = append(set, p.RefPrefix)
		}
	}
	return set
}

func refspecs(prefixes []string) []string {
	var out []string
	for _, p := range prefixes {
		p = strings.TrimSuffix(p, "/")
		// No `+`: shared refs never move, so an update is never forced.
		out = append(out, p+"/*:"+p+"/*")
	}
	return out
}

// closing is a card finishing at a commit.
type closing struct {
	commit string
	card   *Card
}

// sharedSince is the first release that publishes closing records. A card
// closed under an older pin was judged by its own day's rules on the
// author's machine (1.1 asked for no verification record, 1.0 for no gate
// record), so judging it again by today's rules would fail closings that
// were right when they were made. A card is judged once, by the keel the
// repository pinned where it finished.
const sharedSince = "1.3.0"

// pinnedBefore: the keel.toml at sha pins a release older than v.
func pinnedBefore(root, sha, v string) bool {
	text, ok := gitShow(root, sha, configFile)
	if !ok {
		return false
	}
	var pin struct {
		Keel struct {
			Version string `toml:"version"`
		} `toml:"keel"`
	}
	if _, err := toml.Decode(text, &pin); err != nil {
		return false
	}
	return releaseLess(pin.Keel.Version, v)
}

// releaseLess compares X.Y.Z releases; anything else (a dev pin) is not less.
func releaseLess(a, b string) bool {
	pa, pb := releaseParts(a), releaseParts(b)
	if pa == nil || pb == nil {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

func releaseParts(v string) []int {
	m := releaseRe.FindStringSubmatch(v)
	if m == nil {
		return nil
	}
	var out []int
	for _, f := range strings.Split(m[1], ".") {
		n, _ := strconv.Atoi(f)
		out = append(out, n)
	}
	return out
}

// closingsIn lists every card that finishes in the commits of revs (a
// rev-list range such as "base..HEAD"), oldest first. A merge is compared
// with its first parent, so a branch's closings are found on the branch,
// and a merge that brings them in does not finish them again.
func closingsIn(root string, cfg *Config, revs ...string) ([]closing, int, error) {
	args := append([]string{"-c", "core.quotePath=false", "log", "--reverse", "--topo-order", "--format=@%H", "--name-only", "--no-renames", "--diff-merges=first-parent"}, revs...)
	args = append(args, "--", cfg.Paths.Tasks)
	out, ok := Git(root, args...)
	if !ok {
		return nil, 0, failf("cannot read the history of %s", strings.Join(revs, " "))
	}
	legacy := map[string]bool{}
	for _, n := range LegacyNames(root, cfg) {
		legacy[n] = true
	}
	var found []closing
	older := 0
	sha, old := "", false
	var at *closingAt
	for _, l := range lines(out) {
		switch {
		case strings.HasPrefix(l, "@"):
			sha, at = l[1:], nil
			old = pinnedBefore(root, sha, sharedSince)
		case strings.HasSuffix(l, ".md") && sha != "":
			base := l[strings.LastIndex(l, "/")+1:]
			if strings.HasPrefix(base, "TEMPLATE") || base == "README.md" || legacy[base] {
				continue
			}
			text, ok := gitShow(root, sha, l)
			if !ok {
				continue // deleted here
			}
			card := ParseCard(text, l)
			if !finished(card.Meta["status"]) {
				continue
			}
			if at == nil {
				at = atCommit(root, cfg, sha, "")
			}
			if at.finishes(card) {
				if old {
					older++
					continue
				}
				found = append(found, closing{commit: sha, card: card})
			}
		}
	}
	return found, older, nil
}

// publish writes the closing record of a card finishing at a commit, from
// the local gate record behind its receipt. It returns false (and why) when
// there is nothing to publish: no receipt, the record is not on this
// machine (a teammate closed the card), or the closing does not hold up.
func publish(root string, cfg *Config, c closing) (bool, string) {
	last := lastOK(c.card)
	if last == nil || !receiptTree.MatchString(last.Results) {
		return false, "no bound receipt"
	}
	line := "GATE: " + last.Rev + " ok" + last.Results
	// Judged first, also when already published: a closing rewritten after
	// it was published (amended, rebased with edits) no longer holds, and
	// the pusher should hear it now rather than from CI.
	at := atCommit(root, cfg, c.commit, "")
	if probs := at.judge(c.card); len(probs) > 0 {
		return false, probs[0]
	}
	if _, done := findRecordIn(root, line, closedRefPrefix); done {
		return false, "" // already published
	}
	rec, ok := findRecordIn(root, line, gateRefPrefix)
	if !ok {
		return false, "its gate record is not on this machine"
	}
	now, err := at.boundTree()
	if err != nil {
		return false, err.Error()
	}
	_, _, junk := at.classify(rec, now)
	clean, err := treeWithout(root, rec.tree, junk)
	if err != nil {
		return false, err.Error()
	}
	base := mergeBaseOf(root, at.trunk, rec.parent)
	change := ""
	if base != "" {
		change = changeID(root, cfg, base, clean)
	}
	msg := "keel closing record\n\ncard: " + c.card.Rel + "\n" + line + "\ntested: " + rec.sha + "\n"
	if base != "" && change != "" {
		msg += "base: " + base + "\nchange: " + change + "\n"
	}
	if len(junk) > 0 {
		msg += fmt.Sprintf("left out: %d path(s) that were untracked when the gate ran\n", len(junk))
	}
	sha, out, ok := GitIn(root, "", nil, "commit-tree", clean, "-m", msg)
	if !ok {
		return false, "cannot write the closing record: " + out
	}
	if _, out, ok := GitIn(root, "create "+closedRefPrefix+sha+" "+sha+"\n", nil, "update-ref", "--stdin"); !ok {
		return false, "cannot retain the closing record: " + out
	}
	return true, ""
}

// publishRange publishes the closings in revs and reports the ones that
// could not be, so a pusher sees why CI will refuse them.
func publishRange(root string, cfg *Config, w io.Writer, revs ...string) (int, error) {
	cs, _, err := closingsIn(root, cfg, revs...)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range cs {
		ok, why := publish(root, cfg, c)
		if ok {
			n++
		} else if why != "" {
			fmt.Fprintf(w, "keel sync: %s closes at %s but is not published: %s\n", c.card.Rel, c.commit[:12], why)
		}
	}
	return n, nil
}

// transfer runs git fetch or push of the shared namespaces. Refs the other
// side already has differently (a fault origin recorded twice) are
// rejected one by one and left alone; transfer reports them, it does not
// fail on them.
func transfer(root string, cfg *Config, verb, remote string) (string, bool) {
	args := []string{verb}
	if verb == "push" {
		args = append(args, "--no-verify") // no pre-push recursion
	} else {
		args = append(args, "--no-tags", "--no-write-fetch-head")
	}
	args = append(args, remote)
	args = append(args, refspecs(sharedPrefixes(cfg))...)
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	_, out, ok := GitIn(root, "", env, args...)
	if ok {
		return "", true
	}
	var rejected, other []string
	for _, l := range lines(out) {
		if strings.Contains(l, "[rejected]") || strings.Contains(l, "(would clobber") || strings.Contains(l, "! [") {
			rejected = append(rejected, strings.TrimSpace(l))
		} else if strings.TrimSpace(l) != "" {
			other = append(other, strings.TrimSpace(l))
		}
	}
	if len(rejected) > 0 && !failedOutright(other) {
		return fmt.Sprintf("%d ref(s) differ on %s and were left as they are", len(rejected), remote), true
	}
	return tail(out, 3), false
}

func failedOutright(ls []string) bool {
	for _, l := range ls {
		if strings.HasPrefix(l, "fatal:") || strings.Contains(l, "Could not read") || strings.Contains(l, "Permission denied") || strings.Contains(l, "denied") {
			return true
		}
	}
	return false
}

type syncOpts struct {
	remote     string
	push, pull bool
}

// Sync fetches the shared evidence from the remote, publishes the closings
// of this branch (since it left trunk) and pushes the shared evidence.
func Sync(root string, cfg *Config, o syncOpts, w io.Writer) error {
	remote := orStr(o.remote, cfg.Sync.Remote)
	if !o.push && !o.pull {
		o.push, o.pull = true, true
	}
	var notes []string
	if o.pull {
		note, ok := transfer(root, cfg, "fetch", remote)
		if !ok {
			return failf("keel sync: cannot fetch evidence from %s:\n%s", remote, note)
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	published := 0
	if o.push {
		base := mergeBaseOf(root, cfg.Guard.Base, "HEAD")
		revs := []string{"HEAD"}
		if base != "" {
			revs = []string{base + "..HEAD"}
		}
		n, err := publishRange(root, cfg, w, revs...)
		if err != nil {
			return err
		}
		published = n
		note, ok := transfer(root, cfg, "push", remote)
		if !ok {
			return failf("keel sync: cannot push evidence to %s (a host may need permission to create refs under refs/keel/):\n%s", remote, note)
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	counts := []string{}
	for _, p := range sharedPrefixes(cfg) {
		out, _ := Git(root, "for-each-ref", "--format=x", p)
		counts = append(counts, fmt.Sprintf("%s %d", strings.TrimSuffix(strings.TrimPrefix(p, "refs/keel/"), "/"), len(lines(out))))
	}
	sort.Strings(counts)
	fmt.Fprintf(w, "sync: %s; %d closing(s) published; local evidence: %s\n", remote, published, strings.Join(counts, ", "))
	for _, n := range notes {
		fmt.Fprintln(w, "      "+n)
	}
	return nil
}

// PrePush is the pre-push hook: publish the closings being pushed and push
// the shared evidence beside them. It never blocks the push; at worst it
// says, in one line, what CI will be missing.
func PrePush(root string, cfg *Config, remote string, stdin io.Reader, w io.Writer) {
	if cfg.Sync.Auto != nil && !*cfg.Sync.Auto || os.Getenv("KEEL_SYNC") == "0" {
		return
	}
	b, _ := io.ReadAll(stdin)
	var revs []string
	for _, l := range lines(string(b)) {
		f := strings.Fields(l) // <local ref> <local sha> <remote ref> <remote sha>
		if len(f) != 4 || strings.Trim(f[1], "0") == "" || !strings.HasPrefix(f[0], "refs/heads/") {
			continue // a delete, or not a branch
		}
		revs = append(revs, f[1])
	}
	if len(revs) == 0 {
		return
	}
	// What the remote does not have yet. --remotes is only the remote's
	// last known state: anything already there is skipped at publish time.
	// A push to a bare URL has no such state; stop where the branch left
	// trunk instead of walking all of history.
	if out, _ := Git(root, "for-each-ref", "--count=1", "refs/remotes/"+remote+"/"); out != "" {
		revs = append(revs, "--not", "--remotes="+remote)
	} else if mb := mergeBaseOf(root, cfg.Guard.Base, "HEAD"); mb != "" {
		revs = append(revs, "--not", mb)
	}
	if _, err := publishRange(root, cfg, w, revs...); err != nil {
		fmt.Fprintf(w, "keel: evidence not pushed: %v\n", err)
		return
	}
	if note, ok := transfer(root, cfg, "push", remote); !ok {
		fmt.Fprintf(w, "keel: evidence not pushed to %s (run `keel sync` later): %s\n", remote, strings.ReplaceAll(note, "\n", " "))
	}
}
