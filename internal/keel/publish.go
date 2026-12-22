package keel

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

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
// A push sends only the evidence the pushed cards reference (their RED
// commits, verification records, fault origins and closing records), never
// a whole namespace: a retained snapshot of a private branch stays private
// until a card that names it is shared.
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

// pinnedBefore: the keel.toml at sha pins a release older than v, or no
// release at all (keel was not there, or predates pinning). A dev pin
// (a source build) is never older.
func pinnedBefore(root, sha, v string) bool {
	pin := pinAt(root, sha)
	return pin == "" || releaseLess(pin, v)
}

// pinAt is the keel release keel.toml pins at sha ("" if none).
func pinAt(root, sha string) string {
	text, ok := gitShow(root, sha, configFile)
	if !ok {
		return ""
	}
	var pin struct {
		Keel struct {
			Version string `toml:"version"`
		} `toml:"keel"`
	}
	if _, err := toml.Decode(text, &pin); err != nil {
		return ""
	}
	return pin.Keel.Version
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
//
// floor is the release pinned where the range starts ("" for none): a
// closing pinned below sharedSince is skipped only if it is not also below
// floor, so a branch cannot dodge CI by downgrading its pin.
func closingsIn(root string, cfg *Config, floor string, revs ...string) ([]closing, int, error) {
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
			old = pinnedBefore(root, sha, sharedSince) && (floor == "" || !pinnedBefore(root, sha, floor))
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
//
// trunk is what the remote's trunk was before this push: the closings are
// measured from it, as CI will measure them.
func publish(root string, cfg *Config, trunk string, c closing) (bool, string) {
	last := lastOK(c.card)
	if last == nil || !receiptTree.MatchString(last.Results) {
		return false, "no bound receipt"
	}
	line := "GATE: " + last.Rev + " ok" + last.Results
	// Judged first, also when already published: a closing rewritten after
	// it was published (amended, rebased with edits) no longer holds, and
	// the pusher should hear it now rather than from CI.
	at := atCommit(root, cfg, c.commit, trunk)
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
func publishRange(root string, cfg *Config, trunk string, w io.Writer, revs ...string) (int, error) {
	cs, _, err := closingsIn(root, cfg, "", revs...)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range cs {
		ok, why := publish(root, cfg, trunk, c)
		if ok {
			n++
		} else if why != "" {
			fmt.Fprintf(w, "keel sync: %s closes at %s but is not published: %s\n", c.card.Rel, c.commit[:12], why)
		}
	}
	return n, nil
}

// remoteTrunk is the remote's trunk as last fetched, else the local one.
func remoteTrunk(root string, cfg *Config, remote string) string {
	ref := "refs/remotes/" + remote + "/" + cfg.Guard.Base
	if _, ok := Git(root, "rev-parse", "--verify", "--quiet", ref); ok {
		return ref
	}
	return cfg.Guard.Base
}

// evidenceFor lists the shared refs the cards at revs reference: the
// retained commits their RED lines name, the verification records written
// for them, their faults' origins, and the closing records of their
// receipts.
func evidenceFor(root string, cfg *Config, revs []string) []string {
	cards := map[string]*Card{}
	for _, rev := range revs {
		out, _ := Git(root, "-c", "core.quotePath=false", "ls-tree", "-r", "--name-only", rev, "--", cfg.Paths.Tasks)
		for _, p := range lines(out) {
			if !strings.HasSuffix(p, ".md") || cards[rev+":"+p] != nil {
				continue
			}
			if text, ok := gitShow(root, rev, p); ok {
				cards[rev+":"+p] = ParseCard(text, p)
			}
		}
	}
	have := map[string]bool{}
	prefixes := sharedPrefixes(cfg)
	if len(prefixes) > 0 {
		out, _ := Git(root, append([]string{"for-each-ref", "--format=%(refname)"}, prefixes...)...)
		for _, r := range lines(out) {
			if r != "" {
				have[r] = true
			}
		}
	}
	set := map[string]bool{}
	add := func(ref string) {
		if have[ref] {
			set[ref] = true
		}
	}
	rels, receipts := map[string]bool{}, map[string]bool{}
	res := newCommitResolver(root)
	defer res.Close()
	for _, c := range cards {
		rels[c.Rel] = true
		for _, red := range c.Reds {
			if sha, ok := res.Resolve(red.Revision); ok {
				for _, prefix := range prefixes {
					add(prefix + sha)
				}
			}
		}
		for _, inj := range c.Injects {
			add(faultRefPrefix + faultKey(inj))
		}
		for _, g := range c.Gates {
			receipts["GATE: "+g.Rev+" "+g.Verdict+g.Results] = true
		}
	}
	for _, prefix := range []string{verifiedRefPrefix, closedRefPrefix} {
		out, _ := Git(root, "for-each-ref", "--format=%(refname)%00%(contents)%00", prefix)
		for _, chunk := range strings.Split(out, "\x00\n") {
			ref, body, _ := strings.Cut(strings.TrimPrefix(chunk, "\n"), "\x00")
			var card string
			hit := false
			for _, l := range lines(strings.TrimSuffix(body, "\x00")) {
				l = strings.TrimSpace(l)
				if c, ok := strings.CutPrefix(l, "card: "); ok {
					card = c
				}
				if receipts[l] {
					hit = true
				}
			}
			if rels[card] && (prefix == verifiedRefPrefix || hit) {
				add(ref)
			}
		}
	}
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

func syncTimeout(cfg *Config) time.Duration {
	if cfg == nil || cfg.Sync.TimeoutS <= 0 {
		return 0
	}
	return time.Duration(cfg.Sync.TimeoutS) * time.Second
}

// fetchEvidence fetches every shared namespace: what others prove is never
// private to this machine. Refs that differ here (a fault origin recorded
// twice) are left as they are.
func fetchEvidence(root string, cfg *Config, remote string) (string, bool) {
	args := append([]string{"fetch", "--no-tags", "--no-write-fetch-head", remote}, refspecs(sharedPrefixes(cfg))...)
	return gitTransfer(root, args, syncTimeout(cfg))
}

// pushEvidence pushes the given refs (in batches, to stay under argument
// limits), skipping refs the remote already holds at the same object id.
func pushEvidence(root string, cfg *Config, remote string, refs []string) (string, bool) {
	timeout := syncTimeout(cfg)
	refs = filterUnpushedRefs(root, remote, sharedPrefixes(cfg), refs, timeout)
	var notes []string
	for len(refs) > 0 {
		n := min(len(refs), 200)
		args := []string{"push", "--no-verify", remote} // --no-verify: no pre-push recursion
		for _, r := range refs[:n] {
			args = append(args, r+":"+r) // no `+`: shared refs never move
		}
		refs = refs[n:]
		note, ok := gitTransfer(root, args, timeout)
		if !ok {
			return note, false
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	return strings.Join(notes, "; "), true
}

// filterUnpushedRefs drops refs that already exist on remote with the exact
// same object id, so pre-push and sync do not re-send thousands of unchanged
// refs in batches on every push. Queries every shared prefix (including custom
// red.ref_prefix values such as refs/xeno/red/). If ls-remote fails or times
// out, every ref is kept so the push itself reports the error.
func filterUnpushedRefs(root, remote string, prefixes, refs []string, timeout time.Duration) []string {
	if len(refs) == 0 {
		return nil
	}
	if len(prefixes) == 0 {
		prefixes = []string{"refs/keel/"}
	}
	lsArgs := []string{"ls-remote", remote}
	for _, p := range prefixes {
		lsArgs = append(lsArgs, strings.TrimSuffix(p, "/")+"/*")
	}
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	r, err := Run(root, env, timeout, "", "git", lsArgs...)
	if err != nil || r.TimedOut || r.Code != 0 {
		return refs
	}
	remoteOID := map[string]string{}
	for _, l := range lines(strings.TrimSpace(r.Stdout)) {
		if f := strings.Fields(l); len(f) == 2 {
			remoteOID[f[1]] = f[0]
		}
	}
	if len(remoteOID) == 0 {
		return refs
	}
	localOut, ok := Git(root, append([]string{"for-each-ref", "--format=%(refname) %(objectname)"}, prefixes...)...)
	if !ok {
		return refs
	}
	localOID := map[string]string{}
	for _, l := range lines(localOut) {
		if f := strings.Fields(l); len(f) == 2 {
			localOID[f[0]] = f[1]
		}
	}
	var todo []string
	for _, ref := range refs {
		if rOID, exists := remoteOID[ref]; exists && localOID[ref] != "" && rOID == localOID[ref] {
			continue
		}
		todo = append(todo, ref)
	}
	return todo
}

// gitTransfer runs a fetch or push with an optional wall-clock timeout so a
// stalled remote or proxy never hangs pre-push or sync indefinitely.
func gitTransfer(root string, args []string, timeout time.Duration) (string, bool) {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	r, err := Run(root, env, timeout, "", "git", args...)
	if err != nil {
		return err.Error(), false
	}
	if r.TimedOut {
		return fmt.Sprintf("timed out after %ds", int(timeout.Seconds())), false
	}
	if r.Code == 0 {
		return "", true
	}
	return transferOutcome(strings.TrimSpace(r.Out))
}

// transferOutcome reads a failed fetch or push. A ref the other side has
// differently is rejected on its own (` ! [rejected]`) and only reported;
// anything else (a host's hook or permission refusing a ref, a network
// error) is a failure, also when it comes alongside such rejections, so
// nobody believes evidence was shared that was not.
func transferOutcome(out string) (string, bool) {
	differ := 0
	for _, l := range lines(out) {
		t := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(t, "! [rejected]"):
			differ++
		case strings.HasPrefix(t, "! [") || strings.HasPrefix(t, "fatal:"):
			return tail(out, 3), false
		}
	}
	if differ > 0 {
		return fmt.Sprintf("%d ref(s) differ on the remote and were left as they are", differ), true
	}
	return tail(out, 3), false
}

type syncOpts struct {
	remote     string
	push, pull bool
}

// Sync fetches the shared evidence from the remote, publishes the closings
// of this branch (since it left the remote's trunk) and pushes the evidence
// the cards at HEAD reference.
func Sync(root string, cfg *Config, o syncOpts, w io.Writer) error {
	remote := orStr(o.remote, cfg.Sync.Remote)
	if !o.push && !o.pull {
		o.push, o.pull = true, true
	}
	var notes []string
	if o.pull {
		note, ok := fetchEvidence(root, cfg, remote)
		if !ok {
			return failf("keel sync: cannot fetch evidence from %s:\n%s", remote, note)
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	published, pushed := 0, 0
	if o.push {
		trunk := remoteTrunk(root, cfg, remote)
		revs := []string{"HEAD"}
		if base := mergeBaseOf(root, trunk, "HEAD"); base != "" {
			revs = []string{base + "..HEAD"}
		}
		n, err := publishRange(root, cfg, trunk, w, revs...)
		if err != nil {
			return err
		}
		published = n
		refs := evidenceFor(root, cfg, []string{"HEAD"})
		pushed = len(refs)
		note, ok := pushEvidence(root, cfg, remote, refs)
		if !ok {
			return failf("keel sync: cannot push evidence to %s (a host may need permission to create refs under refs/keel/):\n%s", remote, note)
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	fmt.Fprintf(w, "sync: %s; %d closing(s) published; %d evidence ref(s) for the cards at HEAD pushed\n", remote, published, pushed)
	for _, n := range notes {
		fmt.Fprintln(w, "      "+n)
	}
	return nil
}

// PrePush is the pre-push hook: publish the closings being pushed, push
// the evidence the pushed cards reference, and—when pushing trunk—remind
// about merged, clean worktrees that can be reviewed for removal. It never
// blocks the push.
func PrePush(root string, cfg *Config, remote string, stdin io.Reader, w io.Writer) {
	b, _ := io.ReadAll(stdin)
	var tips []string
	pushingTrunk := false
	baseRef := "refs/heads/" + cfg.Guard.Base
	for _, l := range lines(string(b)) {
		f := strings.Fields(l) // <local ref> <local sha> <remote ref> <remote sha>
		if len(f) != 4 || strings.Trim(f[1], "0") == "" || !strings.HasPrefix(f[0], "refs/heads/") {
			continue // a delete, or not a branch
		}
		if cfg.Guard.Base != "" && (f[0] == baseRef || f[2] == baseRef) {
			pushingTrunk = true
		}
		tips = append(tips, f[1])
	}
	defer func() {
		if pushingTrunk {
			if n := cleanableWorktrees(root, cfg); n > 0 {
				fmt.Fprintf(w, "keel: %d worktree(s) are merged into %s and clean; review with `keel worktree clean` (remove with `keel worktree clean --apply --delete-branch`)\n", n, cfg.Guard.Base)
			}
		}
	}()
	if cfg.Sync.Auto != nil && !*cfg.Sync.Auto || os.Getenv("KEEL_SYNC") == "0" {
		return
	}
	if len(tips) == 0 {
		return
	}
	trunk := remoteTrunk(root, cfg, remote)
	// What the remote does not have yet. --remotes is only the remote's
	// last known state: anything already there is skipped at publish time.
	// A push to a bare URL has no such state; stop where the branch left
	// trunk instead of walking all of history.
	revs := append([]string{}, tips...)
	if out, _ := Git(root, "for-each-ref", "--count=1", "refs/remotes/"+remote+"/"); out != "" {
		revs = append(revs, "--not", "--remotes="+remote)
	} else if mb := mergeBaseOf(root, trunk, "HEAD"); mb != "" {
		revs = append(revs, "--not", mb)
	}
	if _, err := publishRange(root, cfg, trunk, w, revs...); err != nil {
		fmt.Fprintf(w, "keel: evidence not pushed: %v\n", err)
		return
	}
	if note, ok := pushEvidence(root, cfg, remote, evidenceFor(root, cfg, tips)); !ok {
		fmt.Fprintf(w, "keel: evidence not pushed to %s (run `keel sync` later): %s\n", remote, strings.ReplaceAll(note, "\n", " "))
	}
}
