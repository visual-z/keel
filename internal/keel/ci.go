package keel

import (
	"fmt"
	"io"
	"strings"
)

type ciOpts struct {
	base    string // where the checked range starts (default: merge base with guard.base)
	noFetch bool
}

// CI judges a pushed branch the way the hooks judge a local commit, so
// that what reaches trunk does not depend on every contributor's hooks
// having run (a merge made on the hosting site, a squash, --no-verify, a
// rebase: none of them runs pre-commit).
//
// It runs the fast checks at HEAD (lint, freeze-check, check-docs,
// check-boundaries, assert-guard over the whole range), which also catches
// limits that two branches each kept but their merge exceeds. Then every
// card that finishes in base..HEAD is judged on the commit where it
// finishes, from the evidence `keel sync` shared. Tests are not re-run:
// CI runs the project's own suite; keel checks what the cards claim.
func CI(root string, cfg *Config, o ciOpts, w io.Writer) error {
	if out, _ := Git(root, "rev-parse", "--is-shallow-repository"); out == "true" {
		return failf("keel ci needs full history (a card's freeze point and RED commits are in it): fetch with depth 0, e.g. actions/checkout `fetch-depth: 0`")
	}
	if !o.noFetch {
		if note, ok := fetchEvidence(root, cfg, cfg.Sync.Remote); !ok {
			fmt.Fprintf(w, "ci: evidence not fetched from %s (%s); judging with what is here\n", cfg.Sync.Remote, strings.ReplaceAll(note, "\n", " "))
		}
	}
	base := o.base
	label := base
	if base == "" {
		base = mergeBaseOf(root, cfg.Guard.Base, "HEAD")
		label = "merge base with " + cfg.Guard.Base
		if base == "" {
			return failf("cannot find where HEAD left %s; pass --base", cfg.Guard.Base)
		}
	} else if sha, ok := Git(root, "rev-parse", "--verify", "--quiet", base+"^{commit}"); ok {
		base = sha
	} else {
		return usagef("--base %s is not a commit", o.base)
	}

	var failed []string
	for _, step := range []struct {
		name string
		fn   func() error
	}{
		{"lint", func() error { return lint(root, cfg, nil, false, w) }},
		{"freeze-check", func() error { return freezeCheck(root, cfg, nil, false, w) }},
		{"check-docs", func() error { return CheckDocs(root, cfg, w) }},
		{"check-boundaries", func() error { return CheckBoundaries(root, cfg, w) }},
		{"assert-guard", func() error { return assertGuard(root, cfg, base, "", false, w) }},
	} {
		if err := step.fn(); err != nil {
			fmt.Fprintf(w, "FAIL  %s\n", err)
			failed = append(failed, step.name)
		}
	}

	cs, older, err := closingsIn(root, cfg, pinAt(root, base), base+"..HEAD")
	if err != nil {
		return err
	}
	bad := 0
	for _, c := range cs {
		// Measured from the trunk as it was before this range: once a
		// branch is merged, its commits are on the trunk branch too.
		at := atCommit(root, cfg, c.commit, base)
		probs := at.judge(c.card)
		if len(probs) == 0 {
			continue
		}
		bad++
		fmt.Fprintf(w, "FAIL  %s (finishes at %s)\n", c.card.Rel, c.commit[:12])
		for _, p := range probs {
			fmt.Fprintf(w, "      - %s\n", p)
		}
	}
	note := ""
	if older > 0 {
		note = fmt.Sprintf("; %d closed under keel < %s, judged then by their own hooks", older, sharedSince)
	}
	fmt.Fprintf(w, "ci: %d closing(s) since %s, %d with problems%s\n", len(cs), label, bad, note)
	if bad > 0 {
		failed = append(failed, "closings")
	}
	if len(failed) > 0 {
		return failf("ci: %s failed", strings.Join(failed, ", "))
	}
	return nil
}
