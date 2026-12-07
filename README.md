# keel

**English** | [中文](README.zh-CN.md)

A language-agnostic workspace template, plus `keel`: a single static binary that checks what task cards claim.

keel treats each task card as a **claim to be proven**. The definition of done is the specification, the tests are the proof, and `keel` is the proof checker. keel re-derives every claim a card makes from git and from real exit codes, and never takes the card's word for it. Typical claims are "this test was red before the fix", "the definition of done was not relaxed" and "the gate passed".

## Why

Letting a coding agent report its own "done" is unreliable. The usual shortcuts are:

- deleting assertions or adding skips;
- exiting the process before the asserts run;
- loosening the acceptance criteria;
- writing a test that was never red.

People under deadline pressure take the same shortcuts. keel's answer is to **trust only the checker**: a claim that a machine cannot re-verify does not count.

Your build tools (cargo, go, bun, tsc, pytest) check the *code*. keel checks *claims about history*, which no language toolchain checks:

- "this test failed at commit X";
- "this criterion is unchanged since the card was opened";
- "this diff removed an assertion";
- "this receipt covers every gate step".

That layer does not depend on the project's language, so keel is written once, in Go, and shipped as one binary with no runtime dependencies. Each project pins its version, the same way `rust-toolchain.toml` pins rustc.

## Install

```bash
mise use github:visual-z/keel@1.4.0                 # recommended: pins it in mise.toml
go install github.com/visual-z/keel/cmd/keel@v1.4.0 # with a Go toolchain
```

You can also download an archive from [Releases](https://github.com/visual-z/keel/releases) and verify it against `checksums.txt`.

Every repository pins the release it is checked with in `keel.toml` (`[keel] version = "1.4.0"`). Any other keel on `PATH` switches to that release, the way `GOTOOLCHAIN=auto` and bazelisk do: it installs it from the release, checked against `checksums.txt`, and runs it. A result never depends on which keel happens to be on `PATH`. `KEEL_TOOLCHAIN=local` never downloads.

## Start a project

```bash
mkdir demo && cd demo
keel init --name demo --stack cargo       # presets: cargo, go, bun, vitest, jest, pytest
keel new feat skeleton
```

For an existing project, run `keel adopt --stack <preset>`. It adds only the missing pieces (`keel.toml`, the card templates, the manual `docs/KEEL.md` and the hooks) and freezes the cards that predate keel into a legacy list. That list may only shrink, and every new card must comply.

## What keel checks

| Command | The claim it verifies |
|---|---|
| `verify-red <card>` | *"This test was red before the fix."* keel re-runs the test in a throwaway worktree at the RED commit, where it must fail, and then in the working tree, where it must pass. With `repeat = N` every run must agree. Compile errors, load errors, skipped or zero selected tests, timeouts, crashes, and exit codes that disagree with the report do not count as red. Only a card that verifies in full leaves a record under `refs/keel/verified/`, and a card cannot reach awaiting-author or done while any of its claims lacks one. |
| `verify-red` (fault patch) | *"The tests really catch this bug."* keel applies the card's `keel-inject` patch to HEAD and requires the tests to go red. The patch may touch product code only, never tests. A patch that no longer applies is committed where it does and carried to HEAD by a three-way merge, so moves and shifted context are followed; a fault whose code was rewritten is reported, not guessed at. |
| `freeze-check` | *"The definition of done was not relaxed."* keel compares the card with the commit that opened it. Criteria may only be added; changing one needs an author-confirmed revision. |
| `assert-guard` | *"No test was weakened."* keel scans the diff for removed assertions, new skip/only markers, early exits and `__eq__` overrides in tests, and deleted test files. A moved test is compared with its old content, so a layout change is clean; moving a test out of the test paths counts as deleting it. `--card` compares from where the card opened, which also works on trunk, where the merge base is HEAD itself. |
| `gate --record <card>` | *"Every check passed."* keel reads each step's exit code directly and counts the tests that actually ran (zero ran means failure). It names the tests that failed. A step may re-run those alone (`retries`): a test that passes every time alone is a flake, named in the receipt, while one that fails alone is a real failure. `--record` also guards the card from where it opened. Only a passing gate is recorded, as a commit of the tested tree under `refs/keel/gate/`, and the receipt names that tree. A card can only be closed with a receipt whose tree is the tree being closed, so a hand-written or stale receipt does not count. Notes written after the gate do not make it stale. A card is judged once, on the commit where it finishes (awaiting-author or done), so merging a branch does not re-judge the cards it closed. In a worktree shared with other sessions, `--staged` tests exactly what is staged, in a throwaway worktree. |
| `replay [--since REV]` | *"The tests still catch every fault they once caught."* keel re-applies every card's fault to HEAD and requires red. A fault the tests no longer catch fails. |
| `audit-red` | Every claim, in legacy cards too, names a commit that is retained under `refs/keel/red/`. |
| `ci [--base REV]` | *"What reached the branch was proved, whoever pushed it."* Hooks don't run on a hosting-site merge, a squash, a rebase or `--no-verify`, so CI judges every card that finishes in REV..HEAD on its own commit, with the hook's rules, from the evidence `keel sync` shared. A branch rebased onto a newer trunk keeps its receipts when its own diff is identical to the tested one apart from line positions (the idea behind `git cherry`, but whitespace counts); a conflict resolution or any edit needs a new gate, and a card closed directly on trunk still needs exactly the tested tree. Tests are not re-run. |
| `sync` | Evidence is git refs, which git does not push or fetch by default. `sync` (and the pre-push hook, which never blocks a push) exchanges the shareable ones: verification records, retained RED commits, fault origins, and one closing record per closed card. A push sends only what the pushed cards reference. A closing record holds the tested tree without the files that were only lying around untracked during the gate, so nothing that isn't already project history leaves the machine. Shared refs are named by content, so teammates never need to merge them. |
| `status [--worktrees]` | Each active card's handoff notes, which live in the card instead of a log every branch appends to. Also the files another worktree changes too, and with `--worktrees` every worktree, with merged, clean ones marked. Nothing is ever removed. |
| `worktree add\|clean` | `add <path> [rev] [-b B] [--seed p1,p2 \| --no-seed]` creates a worktree and optionally copy-on-write clones configured `[worktree] seed` paths (never falling back to a full copy). `clean [--apply] [--delete-branch]` suggests merged, clean, unlocked worktrees to remove (dry run by default); `--apply` removes them safely without `--force`. |
| `lint`, `check-docs`, `check-boundaries` | Card structure and evidence; doc budgets, links, stale map paths, unique decision ids, registries, glossary; regex architecture boundaries. |

keel reads test results from **output formats, not tools**. It prefers structured output (`go test -json`, JUnit XML) and parses text only where no stable structured format exists (cargo, bun). Full manual: [template/docs/KEEL.md](template/docs/KEEL.md) (in Chinese, like the rest of the process docs).

## Prior art and what was taken from it

| Project | What keel takes |
|---|---|
| [lefthook](https://github.com/evilmartians/lefthook), [prek](https://github.com/j178/prek) | A cross-language developer tool is one static binary with no runtime. prek exists because pre-commit's Python dependency was a burden, which is the same reason keel left Python. |
| [mise](https://mise.jdx.dev/dev-tools/backends/github.html) / [aqua](https://aquaproj.github.io/docs/) | Each repository pins tool versions; tools install from GitHub Releases named `<name>_<version>_<os>_<arch>.tar.gz`. |
| [git-test](https://github.com/mhagger/git-test) | Key test results by the tested tree, not the commit, and keep them in the repository. |
| [git-appraise](https://github.com/google/git-appraise), [beads](https://github.com/steveyegge/beads) | Data kept in git refs is exchanged by explicit commands, not by changing the remote's default refspecs. |
| `git cherry` / `git patch-id` | A rebased change is recognised by its diff without line positions, not by its commit or tree (keel also counts whitespace, which patch-id ignores). |
| [towncrier](https://github.com/twisted/towncrier), GitLab's [changelog fix](https://about.gitlab.com/blog/solving-gitlabs-changelog-conflict-crisis/) | A file every branch appends to conflicts on almost every merge: give each change its own place (for keel, the card). |
| [log4brains](https://github.com/thomvaill/log4brains), [MADR#28](https://github.com/adr/madr/issues/28) | Sequential decision numbers collide across branches; ids are slugs, checked only for uniqueness. |
| [Go toolchains](https://go.dev/doc/toolchain), bazelisk | The binary on `PATH` runs the release the repository pins, downloading and verifying it if needed. |
| Gradle test-retry, Playwright | Re-run only what failed, report a first-attempt failure even when a retry passes, and never retry a mass failure. |
| [regression-witness](https://github.com/qjf1597300-cloud/regression-witness) | Judge before/after runs from JUnit XML rather than text. The exit code must agree with the report, and repeated runs must agree. Missing, skipped and errored tests are never evidence. |
| SWE-bench FAIL_TO_PASS | A fix is evidenced by named tests that fail before it and pass after it. |
| [testscript](https://github.com/rogpeppe/go-internal) (go-internal) | keel's end-to-end tests are scripted scenario repositories, the way the Go team tests the `go` command. |
| xeno's `verify-red.ts` | The original: RED claims re-run in a throwaway worktree, snapshots retained under refs, strict bun summaries. Its tests were ported as keel scenarios. |

The design principles behind the card format are in [template/docs/PRINCIPLES.md](template/docs/PRINCIPLES.md). They draw on lessons from formal verification at scale, long-running agent harnesses and research on reward hacking.

## Layout

```
cmd/keel/            the binary
internal/keel/       the checks; testdata/script/*.txtar are end-to-end scenarios
internal/selfmut/    breaks each check in turn and requires the tests to notice
template/            what `keel init` writes (embedded in the binary)
  presets/           keel.toml per stack
scripts/release.sh   cross-compile, checksum and publish a release (no CI)
keel.toml            keel checks its own repository
```

## Developing keel

```bash
go test -race ./...           # unit tests + scenario repositories
go run ./internal/selfmut     # every check must have a test that catches its removal
keel gate                     # the repository's own gate
scripts/release.sh 1.4.0 --publish
```

When you add or change a check, add a scenario that catches the violation and one that passes clean input. Then add a mutant to `internal/selfmut`.
