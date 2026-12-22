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
mise use github:visual-z/keel@1.5.0                 # recommended: pins it in mise.toml
go install github.com/visual-z/keel/cmd/keel@v1.5.0 # with a Go toolchain
```

You can also download an archive from [Releases](https://github.com/visual-z/keel/releases) and verify it against `checksums.txt`.

Every repository pins the release it is checked with in `keel.toml` (`[keel] version = "1.5.0"`). Any other keel on `PATH` switches to that release, the way `GOTOOLCHAIN=auto` and bazelisk do: it installs it from the release, checked against `checksums.txt`, and runs it. A result never depends on which keel happens to be on `PATH`. `KEEL_TOOLCHAIN=local` never downloads.

## Start a project

```bash
mkdir demo && cd demo
keel init --name demo --stack cargo       # presets: cargo, go, bun, vitest, jest, pytest
keel new feat skeleton
```

For an existing project, run `keel adopt --stack <preset>`. It adds only the missing pieces (`keel.toml`, the card templates, the manual `docs/KEEL.md` and the hooks) and freezes the cards that predate keel into a legacy list. That list may only shrink, and every new card must comply.

### Typical card workflow

```bash
keel new fix parser-crash                 # 1. open a card (frozen on its opening commit)
keel snapshot tests/parser_test.go        # 2. capture a failing test as a retained RED commit
# ... implement the fix ...
keel verify-red docs/tasks/fix-parser-crash.md   # 3. prove red-before, green-after (or fault patch)
keel gate --record docs/tasks/fix-parser-crash.md # 4. run every gate step + assert-guard, bind receipt to tree
git commit                                # 5. pre-commit hook verifies lint, freeze, docs, boundaries, guard
git push                                  # 6. pre-push syncs referenced evidence refs; CI checks via `keel ci`
```

## What keel checks

| Command | What it verifies or manages |
|---|---|
| `verify-red <card>` | *"This test was red before the fix."* Re-runs each `RED:` claim in a throwaway worktree at the RED commit (must fail) and in the working tree (must pass); with `repeat = N` every run must agree. Compile/load errors, skipped or zero selected tests, timeouts, crashes, and exit codes disagreeing with the report never count as red. A passing card leaves a record under `refs/keel/verified/`, required before `awaiting-author` or `done`. |
| `verify-red` (fault patch) | *"The tests really catch this bug."* Applies the card's `keel-inject` patch (product code only, never tests) to HEAD and requires red. If context has shifted, keel commits the fault where it applies and three-way merges it to HEAD; rewritten code is reported rather than guessed at. |
| `snapshot <path…>` | Commits `HEAD` plus the given paths as a retained RED snapshot under `refs/keel/red/` without disturbing the current branch. |
| `audit-red` | Every `RED:` claim (legacy cards included) names a commit retained under `refs/keel/red/`. |
| `freeze-check` | *"The definition of done was not relaxed."* Compares the card with its opening commit; criteria may only be added unless an author-confirmed revision is recorded. |
| `assert-guard` | *"No test was weakened."* Scans the diff for removed assertions, new skip/only markers, early exits, `__eq__` overrides in tests, and deleted test files. Moved tests are diffed against their old content; moving a test out of `tests.paths` counts as deleting it. `--card` compares from where the card opened (works on trunk too). |
| `gate --record <card>` | *"Every check passed."* Reads each step's exit code directly, requires executed tests > 0, and names failed tests. Configured `retries` re-run only failed tests (scoped by target for cargo): passing every retry alone marks a flake in the receipt; failing alone is a real failure. `--record` also runs `assert-guard --card` and commits the tested tree under `refs/keel/gate/`; closing requires a receipt matching the closing tree (notes/docs in `unbound` do not stale it). Cards are judged once on their closing commit, so merges do not re-judge closed cards. `--staged` tests exactly the index in a throwaway worktree. |
| `replay [--since REV]` | *"The tests still catch every fault they once caught."* Re-applies every card's `keel-inject` fault to HEAD and requires red. |
| `mutate [--base B]` | Runs the configured diff-scoped mutation tool against changed code only. |
| `ci [--base REV]` | *"What reached the branch was proved, whoever pushed it."* Judges every card finishing in `REV..HEAD` on its own commit using hook rules and `keel sync` evidence—no tests re-run. Rebased branches keep receipts if their diff matches apart from line positions (whitespace counts); conflict edits need a new gate, and trunk closings still require the exact tested tree. |
| `sync` | Exchanges shareable `refs/keel/*` evidence (verifications, retained REDs, fault origins, closing records stripped of untracked files) with a remote. Pushes only refs referenced by pushed cards, skips refs the remote already has, and names refs by content so teammates never merge them. |
| `status [--worktrees]` | Shows active cards' handoff notes (stored in each card, not a shared log) and files also modified in other worktrees; `--worktrees` lists every worktree with merged/clean ones marked. |
| `worktree add\|clean` | `add <path> [rev] [-b B] [--seed p1,p2 \| --no-seed]` creates a worktree and optionally CoW-clones configured `[worktree] seed` paths (never falling back to a full copy). `clean [--apply] [--delete-branch]` dry-runs merged, clean, unlocked worktrees by default; `--apply` removes them safely without `--force`. |
| `cache status\|clean` | Inspects `.keel/cache` disk usage and prunes stale or over-budget entries (dry-run by default; `--apply` removes them). `[cache]` sets `max_age_days` (default 14), `max_size_mb` (default 10 GiB), and `keep` for automatic hourly GC. |
| `lint`, `check-docs`, `check-boundaries` | Card structure and closing evidence; doc budgets, links, stale map paths, unique decision IDs, registries, glossary; regex architecture boundaries. |

keel reads test results from **output formats, not tools**. It prefers structured output (`go test -json`, JUnit XML) and parses text only where no stable structured format exists (cargo, bun). Full manual: [template/docs/KEEL.md](template/docs/KEEL.md) (in Chinese, like the rest of the process docs).

## Hooks and execution safety

- **Git hooks (`keel hook`)**: `pre-commit` runs fast checks (`lint`, `freeze-check`, `check-docs`, `check-boundaries`, `assert-guard`) against the staged index; `pre-push` pushes referenced evidence refs (never blocking the push) and reminds you when merged, clean worktrees can be cleaned on trunk pushes; `commit-msg` checks Conventional Commits.
- **Process isolation, tree cleanup & timeouts**: Every `gate` and `verify-red` child runs in its own session (detached from `/dev/tty`) tagged with a per-run token; step exit, timeouts, and signals sweep both the child process group and any `setsid`/`setpgid` escaped descendants, plus temp directories. Steps enforce wall-clock (`timeout_s`, default 1800s) and idle-stall (`idle_timeout_s`, default 600s) limits, while `[sync] timeout_s` (default 120s) keeps stalled remotes from hanging `git push`.
- **Live streaming logs, heartbeats & parallelism**: `gate` streams output live to `.keel/logs/`, emits periodic progress heartbeats during long steps, runs read-only preflight checks and consecutive `parallel = true` steps concurrently while preserving receipt order, and prunes old logs and `.keel/cache` automatically. Under `huacnlee/cargo`, keel auto-omits `CARGO_TARGET_DIR` from isolated `[red].env` and exposes `KEEL_CACHE` / `{cache}` for non-Cargo caches.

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
scripts/release.sh 1.5.0 --publish
```

When you add or change a check, add a scenario that catches the violation and one that passes clean input. Then add a mutant to `internal/selfmut`.
