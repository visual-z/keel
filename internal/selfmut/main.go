// Command selfmut is keel's own mutation test: it breaks one check at a time
// in a copy of the source and requires the test suite to go red. A check
// whose removal no test notices is a check nothing verifies.
//
//	go run ./internal/selfmut            # every mutant
//	go run ./internal/selfmut -anchors   # only check that each anchor is unique
//	go run ./internal/selfmut -run 'pins|refusal'   # only the mutants whose name matches
//
// Add a mutant here whenever you add or change a check in internal/keel.
package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

type mutant struct{ name, file, old, new string }

var mutants = []mutant{
	// verify-red: what counts as red
	{"timeout accepted as red", "runner.go", "\tcase r.TimedOut:\n\t\treturn failf(\"%s: the test run timed out", "\tcase false:\n\t\treturn failf(\"%s: the test run timed out"},
	{"crash accepted as red", "runner.go", "\tcase r.Signaled:\n\t\treturn failf(\"%s: the runner was killed", "\tcase false:\n\t\treturn failf(\"%s: the runner was killed"},
	{"invalid output accepted", "runner.go", "\tcase s.Invalid != \"\":\n\t\treturn failf(\"%s: %s\\n%s\", where, s.Invalid", "\tcase false:\n\t\treturn failf(\"%s: %s\\n%s\", where, s.Invalid"},
	{"zero selected accepted", "runner.go", "\tcase s.Selected == 0:\n\t\treturn failf(\"%s: the filter selected 0 tests; a missing", "\tcase false:\n\t\treturn failf(\"%s: the filter selected 0 tests; a missing"},
	{"passing test accepted", "runner.go", "\tcase r.Code == 0:\n\t\treturn failf(\"%s: the test PASSED", "\tcase false:\n\t\treturn failf(\"%s: the test PASSED"},
	{"wrong exit code accepted", "runner.go", "\tcase !redExitOK(red, r.Code):", "\tcase false:"},
	{"green check skipped", "runner.go", "\tif r.Code != 0 || r.TimedOut || r.Signaled || s.Invalid != \"\" || s.Failed > 0 {", "\tif false {"},
	// parsers
	{"cargo test failure read as compile error", "runner.go", "`(?m)^error\\[E\\d+\\]:|^error: could not compile|^error: linking with`", "`(?m)^error(\\[E\\d+\\])?:|could not compile`"},
	{"cargo counts ignored as run", "runner.go", "\t\ts.Selected += p + f\n", "\t\ts.Selected += p + f + i\n"},
	{"bun loader errors accepted", "runner.go", "\tif bunErrors.MatchString(out) || strings.Contains(out, \"Unhandled error between tests\") {", "\tif false {"},
	{"bun duplicate summaries accepted", "runner.go", "\tif len(pass) != 1 || len(fail) != 1 || !bunRan.MatchString(out) {", "\tif false {"},
	{"go build failure accepted", "runner.go", "\t\tcase e.Action == \"build-fail\":", "\t\tcase false:"},
	{"go package failure accepted", "runner.go", "\t\tif !testFailIn[pkg] {", "\t\tif false {"},
	{"go skip counted as run", "runner.go", "\t\tcase e.Test != \"\" && e.Action == \"skip\":\n\t\t\ts.Skipped++", "\t\tcase e.Test != \"\" && e.Action == \"skip\":\n\t\t\ts.Selected++"},
	{"junit error accepted", "runner.go", "\t\t\tcase len(c.Error) > 0:", "\t\t\tcase false:"},
	{"junit duplicate accepted", "runner.go", "\t\t\tif seen[id] {", "\t\t\tif false {"},
	{"junit missing report accepted", "runner.go", "\t\treturn Summary{Invalid: \"no JUnit report was written", "\t\treturn Summary{Selected: 1, Failed: 1}\n\t\t_ = Summary{Invalid: \"no JUnit report was written"},
	// verify-red mechanics
	{"inject may edit tests", "verify.go", "\t\t\tif bad := testPaths(cfg, plan.touched); len(bad) > 0 {\n\t\t\t\treturn failf(", "\t\t\tif bad := testPaths(cfg, plan.touched); false {\n\t\t\t\treturn failf("},
	{"zero-context patch refused", "fault.go", "\"apply\", \"--cached\", \"--unidiff-zero\", ", "\"apply\", \"--cached\", "},
	{"retained before green", "verify.go", "\t\tpins = append(pins, pin{red.RefPrefix, sha})\n", "\t\tpins = append(pins, pin{red.RefPrefix, sha})\n\t\t_ = Retain(root, red.RefPrefix, sha)\n"},
	{"green shares the fault cache", "runner.go", "\tisolated := filepath.Clean(tree) != filepath.Clean(root)", "\tisolated := true"},
	{"repeat ignored", "verify.go", "\tif o.repeat > 0 {\n\t\t\treturn o.repeat", "\tif false {\n\t\t\treturn o.repeat"},
	{"profile ignored", "config.go", "\tp, ok := c.Red.Profile[profile]", "\tp, ok := c.Red, true"},
	{"args not split", "runner.go", "\t\t\tparts, err := ShellSplit(filter)", "\t\t\tparts, err := []string{filter}, error(nil)"},
	// retention
	{"conflicting ref moved", "git.go", "\tcase RefConflict:\n\t\treturn failf(\"%s%s exists and points elsewhere; refusing", "\tcase RefConflict:\n\t\tGitIn(root, \"\", nil, \"update-ref\", prefix+sha, sha)\n\t\treturn nil\n\t\t_ = failf(\"%s%s exists and points elsewhere; refusing"},
	{"symbolic ref not a conflict", "git.go", "\tif _, ok := Git(root, \"symbolic-ref\", \"--quiet\", ref); ok {", "\tif false {"},
	{"audit retains partially", "verify.go", "\tif retain && clean {", "\tif retain {"},
	// cards
	{"malformed claim ignored", "card.go", "\t\tif redPrefix.MatchString(line) {", "\t\tif redLine.MatchString(line) && hexRev.MatchString(redLine.FindStringSubmatch(line)[2]) {"},
	{"comment claims parsed", "card.go", "\t\t\tif inComment {\n\t\t\t\tinComment = !strings.Contains(line, \"-->\")\n\t\t\t\tcontinue", "\t\t\tif false && inComment {\n\t\t\t\tinComment = !strings.Contains(line, \"-->\")\n\t\t\t\tcontinue"},
	{"unchecked criterion ok", "card.go", "\t\tif len(it.Checks) == 0 {", "\t\tif false {"},
	{"placeholder lint off", "card.go", "\tif started && strings.Contains(c.Text, Placeholder) {", "\tif false && started {"},
	{"done without receipt", "card.go", "\t\tif len(oks) == 0 {", "\t\tif false {"},
	{"partial receipt accepted", "card.go", "\t\t\tif !covered {", "\t\t\tif false && !covered {"},
	{"receipt ignores exit codes", "card.go", "\t\tif found[s] != \"0\" {", "\t\tif _, ok := found[s]; !ok {"},
	{"author check unconfirmed ok", "card.go", "\t\t\t\tif ch.Kind == \"author\" && ch.Confirmed == \"\" {", "\t\t\t\tif false && ch.Kind == \"author\" {"},
	{"red none on behaviour card ok", "card.go", "\tif len(c.RedNone) > 0 && behaviour {", "\tif false {"},
	// freeze
	{"freeze change ignored", "check.go", "\t\t\tcase now.FrozenText() != frozen.Items[id].FrozenText():", "\t\t\tcase false && now != nil:"},
	{"freeze removal ignored", "check.go", "\t\t\tcase !ok:\n\t\t\t\tprobs = append(probs, fmt.Sprintf(\"%s: D%d was removed", "\t\t\tcase false && !ok:\n\t\t\t\tprobs = append(probs, fmt.Sprintf(\"%s: D%d was removed"},
	{"never-committed card ok", "check.go", "\t\t\tif status != \"\" && status != \"todo\" {", "\t\t\tif false {"},
	{"batched freeze follows renames", "history.go", "\"log\", \"--no-renames\", \"--diff-filter=A\"", "\"log\", \"-M\", \"--diff-filter=A\""},
	{"freeze follows renames", "git.go", "\tout, good := Git(root, \"log\", \"--diff-filter=A\", \"--format=%H\", \"--\", rel)", "\tout, good := Git(root, \"log\", \"--diff-filter=A\", \"--follow\", \"--format=%H\", \"--\", rel)"},
	{"staged card not a freeze point", "check.go", "\t\t\t\tif _, inIndex := Git(root, \"cat-file\", \"-e\", \":\"+card.Rel); inIndex {", "\t\t\t\tif _, inIndex := Git(root, \"cat-file\", \"-e\", \":\"+card.Rel); false && inIndex {"},
	{"staged exemption outside the hook", "check.go", "\treturn freezeCheck(root, cfg, cards, false, w)", "\treturn freezeCheck(root, cfg, cards, true, w)"},
	{"legacy growth ignored", "check.go", "\t\t\tif len(grown) > 0 {", "\t\t\tif false {"},
	{"stale legacy entry ignored", "check.go", "\tif len(stale) > 0 && len(cards) == 0 {", "\tif false {"},
	{"legacy cards linted", "card.go", "\t\tif !legacy[filepath.Base(p)] {", "\t\tif true {"},
	// assert-guard
	{"assert drop ignored", "check.go", "\t\tif s.assertDel > s.assertAdd {", "\t\tif false {"},
	{"skip ignored", "check.go", "\t\tif s.skipAdd > 0 {", "\t\tif false {"},
	{"early exit ignored", "check.go", "\t\tif s.suspAdd > 0 {", "\t\tif false {"},
	{"deleted test ignored", "check.go", "\t\tif (GlobMatch(f, t.Paths) || GlobMatch(f, baseTests)) && !allowed[f] {", "\t\tif false {"},
	{"header detection naive", "check.go", "\t\tif inHeader {", "\t\tif inHeader || strings.HasPrefix(line, \"--- \") || strings.HasPrefix(line, \"+++ \") {"},
	// gate
	{"partial gate recordable", "gate.go", "\tif len(o.only) > 0 && o.record != \"\" {", "\tif false {"},
	{"zero-test gate green", "gate.go", "\tcase s.Selected == 0:\n\t\tif code == 0 {\n\t\t\tcode = 1", "\tcase s.Selected == 0:\n\t\tif false {\n\t\t\tcode = 1"},
	// docs
	{"map size ignored", "docs.go", "n > d.AgentsMaxLines {", "n > d.AgentsMaxLines+1000 {"},
	{"broken link ignored", "docs.go", "\t\t\tcase path != \"\" && !exists(filepath.Join(dir, path)):", "\t\t\tcase false && !exists(filepath.Join(dir, path)):"},
	{"absolute link allowed", "docs.go", "\t\t\tcase strings.HasPrefix(path, \"/\"):", "\t\t\tcase false:"},
	{"inline code linked", "docs.go", "\t\tprose := inlineCode.ReplaceAllString(noFence, \"\")", "\t\tprose := noFence"},
	{"ignored paths flagged", "docs.go", "!mapPathExists(root, tok) && !gitIgnored(root, tok) {", "!mapPathExists(root, tok) {"},
	{"decisions unscoped", "docs.go", "\tif body, ok := sectionText(readFile(filepath.Join(root, d.Plan)), d.DecisionsHeading); ok {", "\tif body, ok := readFile(filepath.Join(root, d.Plan)), true; ok {"},
	{"duplicate decision ids accepted", "docs.go", "\t\tif seen[id] {", "\t\tif false {"},
	{"numbered decisions unordered", "docs.go", "\t\t\tif n <= last {", "\t\t\tif false {"},
	{"registry symbol ignored", "docs.go", "\t\t\t} else if !symbolExists(sc, files, tok) {", "\t\t\t} else if false {"},
	{"glossary ignored", "docs.go", "\t\t\t\tif gt.re.MatchString(line) {", "\t\t\t\tif false && gt.re.MatchString(line) {"},
	// boundaries, config, versions, hooks
	{"boundary ignored", "check.go", "\t\t\t\t\tif re.MatchString(line) {\n\t\t\t\t\t\tprobs = append(probs, fmt.Sprintf(\"%s:%d: [%s]", "\t\t\t\t\tif false && re.MatchString(line) {\n\t\t\t\t\t\tprobs = append(probs, fmt.Sprintf(\"%s:%d: [%s]"},
	{"unknown keys accepted", "config.go", "\tif undecoded := md.Undecoded(); len(undecoded) > 0 {", "\tif undecoded := md.Undecoded(); false {\n\t\t_ = undecoded"},
	{"version mismatch accepted", "cli.go", "\tcase have != want:", "\tcase false:"},
	{"pseudo-version is a release", "cli.go", "\tif m := releaseRe.FindStringSubmatch(v); m != nil {\n\t\treturn m[1]\n\t}\n\treturn \"dev\"", "\treturn strings.TrimPrefix(v, \"v\")"},
	{"hook failures swallowed", "cli.go", "\t\t\tif len(failed) > 0 {\n\t\t\t\treturn failf(\"pre-commit:", "\t\t\tif false {\n\t\t\t\treturn failf(\"pre-commit:"},
	{"commit message unchecked", "scaffold.go", "\t\tif !conventional.MatchString(l) {", "\t\tif false {"},
	// anchors, records, tiers, flakes
	{"guard ignores the card anchor", "anchor.go", "\tif cardPath != \"\" {\n\t\tcard, err := LoadCard(root, cardPath)", "\tif false {\n\t\tcard, err := LoadCard(root, cardPath)"},
	{"late baseline narrows the guard", "anchor.go", "\tcase frozen && hasBase && base != freeze && isAncestor(root, base, freeze):", "\tcase frozen && hasBase && base != freeze:"},
	{"gate records without guarding", "gate.go", "\t\tgerr := assertGuard(root, cfg, \"\", guardCard, o.staged, &buf)", "\t\tgerr := error(nil)\n\t\t_ = guardCard"},
	{"failing gate recorded", "gate.go", "\tif !ok {\n\t\tif o.record != \"\" {", "\tif !ok && o.record == \"\" {\n\t\tif o.record != \"\" {"},
	{"receipt without a record accepted", "closing.go", "\trec, ok := findRecord(at.root, line)\n\tif !ok {", "\trec, ok := findRecord(at.root, line)\n\tif !ok && false {"},
	{"stale receipt accepted", "closing.go", "\tif now == rec.tree {\n\t\treturn nil", "\tif true {\n\t\treturn nil"},
	{"untreed receipt accepted", "closing.go", "\tif !receiptTree.MatchString(last.Results) {", "\tif false {"},
	{"tracked deletion ignored", "closing.go", "if f[0] == \"D\" && !rec.published && !trackedAt(at.root, parent, f[1]) && !trackedAt(at.root, rec.parent, f[1]) {", "if f[0] == \"D\" && parent == parent {"},
	{"untracked leftovers stale", "closing.go", "if f[0] == \"D\" && !rec.published && !trackedAt(at.root, parent, f[1]) && !trackedAt(at.root, rec.parent, f[1]) {", "if false && parent == \"\" {"},
	// closing: judged once, where a card finishes
	{"clean merge re-judges the branch's cards", "record.go", "\t\tif sha, ok := strings.CutPrefix(k, \"GITHEAD_\"); ok && hexRev.MatchString(sha) {", "\t\tif sha, ok := strings.CutPrefix(k, \"GITHEAD_\"); false && ok && hexRev.MatchString(sha) {"},
	{"conflicted merge re-judges the branch's cards", "record.go", "\t\tfor _, l := range lines(readFile(p)) {", "\t\tfor _, l := range lines(readFile(p))[:0] {"},
	{"author confirmation re-judged", "closing.go", "s == \"done\" || (s == \"awaiting-author\" && sameEvidence(prev, card))", "s == \"done\""},
	{"unverified claims accepted", "closing.go", "\tprobs := unverifiedClaims(at.root, card)\n", "\tvar probs []string\n"},
	{"verify-red writes no record", "verify.go", "\tif err := WriteVerification(root, card); err != nil {", "\tif err := error(nil); err != nil {"},
	{"awaiting-author partial receipt accepted", "closing.go", "\tcase card.Meta[\"status\"] != \"done\" && !ReceiptCovers(", "\tcase false && !ReceiptCovers("},
	{"awaiting-author without a receipt", "closing.go", "\tcase last == nil:\n\t\treturn append(probs, \"an awaiting-author card", "\tcase false:\n\t\treturn append(probs, \"an awaiting-author card"},
	{"gate's lint judges closings", "closing.go", "\tif !finished(card.Meta[\"status\"]) || (at.commit == \"\" && inGate(at.root)) {", "\tif !finished(card.Meta[\"status\"]) {"},
	{"gate's lint wants the pending receipt", "card.go", "\tif status == \"done\" && !rule.Pending {", "\tif status == \"done\" {"},
	{"left-out files reported as changed", "closing.go", "\t\tif at.staged {", "\t\tif false {"},
	// sharing evidence, judging pushed branches
	{"rebased change not compared", "closing.go", "\tif nowBase == \"\" || recBase == \"\" || nowBase == recBase {\n\t\treturn \"\", \"\", false", "\tif true {\n\t\treturn \"\", \"\", false"},
	{"any rebased change accepted", "closing.go", "\treturn changeID(at.root, at.cfg, nowBase, now) == recPatch", "\treturn recPatch != \"\" || nowBase == \"\""},
	{"exact_tree ignored", "closing.go", "\tif at.cfg.Gate.ExactTree {\n\t\treturn false\n\t}\n\trecBase, nowBase, ok", "\tif false {\n\t\treturn false\n\t}\n\trecBase, nowBase, ok"},
	{"untracked files published", "publish.go", "\tclean, err := treeWithout(root, rec.tree, junk)", "\tclean, err := rec.tree, error(nil)\n\t_ = junk"},
	{"other cards' evidence pushed", "publish.go", "\t\t\tif rels[card] && (prefix == verifiedRefPrefix || hit) {", "\t\t\tif true || rels[card] && hit {"},
	{"pre-push publishes nothing", "publish.go", "\tif _, err := publishRange(root, cfg, trunk, w, revs...); err != nil {\n\t\tfmt.Fprintf(w, \"keel: evidence not pushed", "\tif err := error(nil); err != nil {\n\t\tfmt.Fprintf(w, \"keel: evidence not pushed"},
	{"rewritten closing not reported", "publish.go", "\tif probs := at.judge(c.card); len(probs) > 0 {\n\t\treturn false, probs[0]", "\tif probs := at.judge(c.card); false {\n\t\treturn false, probs[0]"},
	{"worktree overlap ignored", "worktrees.go", "if b.files[p] && !strings.HasPrefix(p, \".keel/\")", "if false && b.files[p] && !strings.HasPrefix(p, \".keel/\")"},
	{"merged worktree not recognised", "worktrees.go", "\twt.merged = !wt.main && !wt.current", "\twt.merged = false && !wt.main && !wt.current"},
	{"handoff not shown", "scaffold.go", "\t\t\tr.handoff = handoffLines(c.Text, 3)", "\t\t\tr.handoff = nil"},
	{"trunk-deleted file left out as scratch", "closing.go", " && !trackedAt(at.root, rec.parent, f[1]) {", " {"},
	{"trunk closings compare changes", "closing.go", "ok && head == at.base {\n\t\t\t\tat.base = \"\"", "ok && head == at.base {\n\t\t\t\t_ = head"},
	{"merged closing measured from current trunk", "ci.go", "\t\tat := atCommit(root, cfg, c.commit, base)", "\t\tat := atCommit(root, cfg, c.commit, \"\")"},
	{"published records shed paths as junk", "closing.go", "!rec.published && !trackedAt(at.root, parent, f[1])", "!trackedAt(at.root, parent, f[1])"},
	{"whitespace ignored in changes", "closing.go", "\t\th.Write([]byte(l))", "\t\th.Write([]byte(strings.Join(strings.Fields(l), \"\")))"},
	{"host refusal reported as success", "publish.go", "\t\tcase strings.HasPrefix(t, \"! [\") || strings.HasPrefix(t, \"fatal:\"):", "\t\tcase strings.HasPrefix(t, \"fatal:\"):"},
	{"push sends whole namespaces", "publish.go", "\tif have[ref] {\n\t\t\tset[ref] = true", "\tfor r := range have {\n\t\t\tset[r] = true"},
	{"downgraded pin skips ci", "publish.go", "&& (floor == \"\" || !pinnedBefore(root, sha, floor))", ""},
	{"old pins re-judged", "publish.go", "\t\t\t\tif old {\n\t\t\t\t\tolder++", "\t\t\t\tif old && false {\n\t\t\t\t\tolder++"},
	{"current pins skipped", "publish.go", "\treturn pin == \"\" || releaseLess(pin, v)", "\treturn pin == pin"},
	{"ci skips closings", "ci.go", "\t\tprobs := at.judge(c.card)", "\t\tprobs := []string(nil)\n\t\t_ = at"},
	// gate: preflight, staged
	{"preflight not first", "gate.go", "\treturn append(first, rest...)", "\t_ = first\n\t_ = rest\n\tout := make([]int, len(steps))\n\tfor i := range out {\n\t\tout[i] = i\n\t}\n\treturn out"},
	{"staged gate tests the working tree", "gate.go", "\t\ttree = wt.Path\n", "\t\t_ = wt.Path\n"},
	{"hook guards the working tree", "cli.go", "return assertGuard(root, cfg, \"\", \"\", true, stdout)", "return assertGuard(root, cfg, \"\", \"\", false, stdout)"},
	// claim notes, names, inline tests
	{"spaced claim note becomes filter", "card.go", "`\\s+#\\s*D\\d+(?:\\s*[,，、]?\\s*D\\d+)*\\s*$`", "`\\s+#\\s*D\\d+(?:\\s*,\\s*D\\d+)*\\s*$`"},
	{"unparsed claim note accepted", "card.go", "\t\t\tif claimTail.MatchString(\" \" + filter) {", "\t\t\tif false {"},
	{"dotted slug refused", "scaffold.go", "`^[a-z0-9]+(?:[.-][a-z0-9]+)*$`", "`^[a-z0-9]+(?:-[a-z0-9]+)*$`"},
	{"dotted card name refused", "card.go", "`-[a-z0-9]+(?:[.-][a-z0-9]+)*\\.md$`", "`-[a-z0-9]+(?:-[a-z0-9]+)*\\.md$`"},
	{"inline marker ignored", "check.go", "\t\tif marker == nil || GlobMatch(path, t.Paths) || !GlobMatch(path, t.InlinePaths) {", "\t\tif true {"},
	{"product assertions unguarded", "check.go", "\t\tif anyMatch(asserts, body) {", "\t\tif test && anyMatch(asserts, body) {"},
	{"tests are unbound", "record.go", "\treturn GlobMatch(path, pats) && !GlobMatch(path, scope)", "\treturn GlobMatch(path, pats) || GlobMatch(path, scope)"},
	{"hook judges the working tree", "cli.go", "{\"lint\", func() error { return lint(root, cfg, nil, true, stdout) }},", "{\"lint\", func() error { return lint(root, cfg, nil, false, stdout) }},"},
	{"flake that fails alone accepted", "gate.go", "\t\t\tif RequireGreen(out, \"retry\") != nil {\n\t\t\t\tbreak", "\t\t\tif RequireGreen(out, \"retry\") != nil && false {\n\t\t\t\tbreak"},
	{"max flaky ignored", "gate.go", "len(failed) <= step.MaxFlaky {", "true {"},
	{"retries on by default", "gate.go", "\t\tif code != 0 && step.Retries > 0 &&", "\t\tif code != 0 && step.Retries >= 0 &&"},
	{"tiered steps run by default", "gate.go", "\t\tif step.Tier != \"\" && step.Tier != o.tier {", "\t\tif false {"},
	{"card tier not required", "gate.go", "\t\tif missing := missingTiers(cfg, card, o.tier); len(missing) > 0 {", "\t\tif missing := missingTiers(cfg, card, o.tier); false {\n\t\t\t_ = missing"},
	{"any step may claim base", "card.go", "\t\tif m[2] == \"0\" || (m[3] != \"\" && rule.External[m[1]]) {", "\t\tif m[2] == \"0\" || m[3] != \"\" {"},
	{"external failure always excused", "gate.go", "\t\t\tif base != 0 {", "\t\t\tif true {"},
	// faults, dependencies, docs, toolchain
	{"fault merge conflict ignored", "fault.go", "\tif !ok {\n\t\tconflicts := lines(out)[1:]", "\tif false {\n\t\tconflicts := lines(out)[1:]"},
	{"decayed fault passes replay", "fault.go", "\tif decayed > 0 || (o.strict && skipped+abnormal > 0) {", "\tif o.strict && skipped+abnormal > 0 {"},
	{"replay faults may edit tests", "fault.go", "\t\t\tif bad := testPaths(cfg, plan.touched); len(bad) > 0 {\n\t\t\t\tabnormal++", "\t\t\tif bad := testPaths(cfg, plan.touched); false {\n\t\t\t\t_ = bad\n\t\t\t\tabnormal++"},
	{"lockfile drift unseen", "git.go", "\t\tif then != readFile(filepath.Join(root, lock)) {", "\t\tif false && then != \"\" {"},
	{"prepare failure ignored", "git.go", "\t\tif err != nil || res.Code != 0 {\n\t\t\tw.Close()", "\t\tif err != nil {\n\t\t\tw.Close()"},
	{"historical links unchecked", "docs.go", "ok && exists(filepath.Join(root, to)) {", "true {\n\t\t\t\t\t\t_ = to\n\t\t\t\t\t\t_ = ok"},
	{"links followed outside history", "docs.go", "\t\t\t\tif GlobMatch(relPath, d.Historical) {", "\t\t\t\tif true {"},
	{"download checksum unchecked", "toolchain.go", "hex.EncodeToString(got[:]) != want {", "hex.EncodeToString(got[:]) == \"\" {"},
	{"switch loops", "toolchain.go", "\tif os.Getenv(switchedEnv) != \"\" {", "\tif false {"},
	{"output race", "util.go", "\tw.mu.Lock()\n\tdefer w.mu.Unlock()\n", ""},
	// worktree management
	{"worktree clean removes without apply", "worktrees.go", "\tif !apply {\n\t\tfor _, wt := range removable {", "\tif false {\n\t\tfor _, wt := range removable {"},
	{"worktree clean removes locked", "worktrees.go", "\t\tcase wt.merged && !wt.locked:\n\t\t\tremovable = append(removable, wt)", "\t\tcase wt.merged:\n\t\t\tremovable = append(removable, wt)"},
	{"worktree add allows escaping seed", "worktrees.go", "\t\t\tif clean == \".\" || filepath.IsAbs(clean) || strings.HasPrefix(clean, \"..\") {", "\t\t\tif false {"},
	{"pre-push skips trunk worktree hint", "publish.go", "\t\tif pushingTrunk {\n\t\t\tif n := cleanableWorktrees(root, cfg); n > 0 {", "\t\tif false && pushingTrunk {\n\t\t\tif n := cleanableWorktrees(root, cfg); n > 0 {"},
	{"gate logs never pruned", "gate.go", "\tif len(names) <= keep {\n\t\treturn", "\tif true || len(names) <= keep {\n\t\treturn"},
	// process session isolation, pipe leaks, idle timeouts, live logs, scoped cargo retries
	{"controlling terminal kept", "proc_unix.go", "Setsid: true", "Setpgid: true"},
	{"pipe leak blocks wait", "util.go", "\tcmd.WaitDelay = procWaitDelay\n", "\t_ = procWaitDelay\n"},
	{"signal leaves child group alive", "proc.go", "\t\t\tterminateChildGroup(p, procKillGrace)", "\t\t\t_ = p"},
	{"idle timeout ignored", "util.go", "\tif opts.IdleTimeout > 0 {", "\tif false && opts.IdleTimeout > 0 {"},
	{"explicit zero timeout overwritten", "config.go", "\t\tif i < len(raw.Gate.Step) && raw.Gate.Step[i].TimeoutS != nil {\n\t\t\tc.Gate.Step[i].TimeoutS = *raw.Gate.Step[i].TimeoutS\n\t\t} else {", "\t\tif i < len(raw.Gate.Step) && raw.Gate.Step[i].TimeoutS != nil && *raw.Gate.Step[i].TimeoutS > 0 {\n\t\t\tc.Gate.Step[i].TimeoutS = *raw.Gate.Step[i].TimeoutS\n\t\t} else {"},
	{"step log buffered until exit", "gate.go", "\tlogFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)\n\tvar stream io.Writer\n\tif logFile != nil {\n\t\tstream = logFile\n\t}", "\tlogFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)\n\tvar stream io.Writer"},
	{"cargo retry loses target", "gate.go", "\t\t\tif target != \"\" {\n\t\t\t\treturn target + \" -- --exact \" + q\n\t\t\t}", "\t\t\tif false && target != \"\" {\n\t\t\t\treturn target + \" -- --exact \" + q\n\t\t\t}"},
	// escaped descendants, custom-prefix sync filtering, huacnlee/cargo, cache GC, parallel gate waves
	{"escaped setsid descendant survives tree kill", "util.go", "\t\tif opts.KillTree {\n\t\t\tif childGroupAlive(pid) {\n\t\t\t\tterminateChildGroup(pid, procKillGrace)\n\t\t\t}\n\t\t\tterminateTaggedProcs(token, procKillGrace)\n\t\t}", "\t\tif false && opts.KillTree {\n\t\t\t_ = token\n\t\t}"},
	{"custom ref prefix not filtered before push", "publish.go", "\tfor _, p := range prefixes {\n\t\tlsArgs = append(lsArgs, strings.TrimSuffix(p, \"/\")+\"/*\")\n\t}", "\t_ = prefixes\n\tlsArgs = append(lsArgs, \"refs/keel/*\")"},
	{"huacnlee cargo still receives CARGO_TARGET_DIR", "runner.go", "\t\t\tif k == \"CARGO_TARGET_DIR\" && cargoIgnoresTargetDir() {", "\t\t\tif false && k == \"CARGO_TARGET_DIR\" && cargoIgnoresTargetDir() {"},
	{"cache clean removes without apply", "cache.go", "\tif !o.apply {\n\t\tfor _, e := range plan.remove {", "\tif false {\n\t\tfor _, e := range plan.remove {"},
	{"cache keep list ignored", "cache.go", "\t\tif e.kept {\n\t\t\tplan.keep = append(plan.keep, e)", "\t\tif false && e.kept {\n\t\t\tplan.keep = append(plan.keep, e)"},
	{"cache size budget ignored", "cache.go", "\tif maxSizeMB > 0 {\n\t\tlimit := int64(maxSizeMB) * 1024 * 1024", "\tif false && maxSizeMB > 0 {\n\t\tlimit := int64(maxSizeMB) * 1024 * 1024"},
	{"parallel wave runs sequentially", "gate.go", "\t\tif len(wave) == 1 {", "\t\tif true || len(wave) == 1 {"},
}

func main() {
	repo, _ := os.Getwd()
	anchorsOnly := false
	var only *regexp.Regexp
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-anchors":
			anchorsOnly = true
		case a == "-run" && i+1 < len(args):
			i++
			only = regexp.MustCompile(args[i])
		default:
			repo = a
		}
	}
	if only != nil {
		var picked []mutant
		for _, m := range mutants {
			if only.MatchString(m.name) {
				picked = append(picked, m)
			}
		}
		mutants = picked
	}
	if anchorsOnly {
		bad := 0
		for _, m := range mutants {
			src, err := os.ReadFile(filepath.Join(repo, "internal", "keel", m.file))
			check(err)
			if n := strings.Count(string(src), m.old); n != 1 {
				fmt.Printf("mutant %q: anchor found %d times in %s\n", m.name, n, m.file)
				bad++
			}
		}
		fmt.Printf("%d mutant(s), %d bad anchor(s)\n", len(mutants), bad)
		if bad > 0 {
			os.Exit(2)
		}
		return
	}
	var survived []string
	for _, m := range mutants {
		dir, err := os.MkdirTemp("", "keel-mut-")
		check(err)
		check(copyTree(repo, dir))
		path := filepath.Join(dir, "internal", "keel", m.file)
		src, err := os.ReadFile(path)
		check(err)
		if n := strings.Count(string(src), m.old); n != 1 {
			fmt.Fprintf(os.Stderr, "mutant %q: anchor found %d times in %s (must be exactly 1)\n", m.name, n, m.file)
			os.Exit(2)
		}
		check(os.WriteFile(path, []byte(strings.Replace(string(src), m.old, m.new, 1)), 0o644))
		args := []string{"test", "-count=1", "./internal/keel/"}
		if m.name == "output race" {
			args = []string{"test", "-race", "-count=1", "-run", "TestRunKeepsStdout", "./internal/keel/"}
		}
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		status := "killed"
		if err == nil {
			status = "SURVIVED"
			survived = append(survived, m.name)
		} else if strings.Contains(string(out), "[build failed]") || strings.Contains(string(out), "[setup failed]") {
			status = "INVALID"
			survived = append(survived, m.name+" (does not compile)")
			fmt.Fprintln(os.Stderr, string(out))
		}
		fmt.Printf("%-9s %s\n", status, m.name)
		os.RemoveAll(dir)
	}
	fmt.Printf("\n%d/%d killed; survived: %v\n", len(mutants)-len(survived), len(mutants), survived)
	if len(survived) > 0 {
		os.Exit(1)
	}
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		r, _ := filepath.Rel(src, p)
		if d.IsDir() && (r == ".git" || r == ".keel" || r == "dist") {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, r)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, _ := d.Info()
		return os.WriteFile(target, b, info.Mode().Perm())
	})
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}
