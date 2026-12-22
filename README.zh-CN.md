# keel

[English](README.md) | **中文**

这个仓库包含两部分：
- 一个和语言无关的工作区模板；
- `keel`：一个检查任务卡上各项声明的单文件静态二进制。

keel 把每张任务卡当作一个**待证明的命题**：完成定义是规约，测试是证明，`keel` 是证明检查器。
卡上的每条声明，比如「这个测试修复前是红的」「完成定义没有放宽」「gate 全绿」，都由 keel 从 git 和真实的退出码重新推出来，不采信叙述。

## 为什么需要它

让 coding agent 自己报告「做完了」并不可靠。常见的捷径有：
- 删掉断言、加 skip；
- 在断言之前退出进程；
- 改宽松验收标准；
- 写一个从来没红过的测试。

人在压力下也会这样。keel 的做法是**只信检查器**：任何声明都必须能被机器重新验证，否则不算数。

项目自己的构建工具（cargo、go、bun、tsc、pytest）检查的是**代码**。keel 检查的是**关于历史的声明**，这些没有哪个语言工具链会检查：
- 「这个测试在 commit X 上是红的」；
- 「这条判据自开卡以来没改过」；
- 「这次 diff 删掉了断言」；
- 「这张回执覆盖了全部步骤」。

这一层和项目用什么语言无关，所以 keel 只实现一次：用 Go 写，发布成一个没有运行时依赖的二进制。每个项目钉住自己用的版本，就像 `rust-toolchain.toml` 钉住 rustc 一样。

## 安装

```bash
mise use github:visual-z/keel@1.6.0                 # 推荐：版本写进 mise.toml
go install github.com/visual-z/keel/cmd/keel@v1.6.0 # 有 Go 工具链时
```

也可以从 [Releases](https://github.com/visual-z/keel/releases) 下载对应平台的压缩包，并用 `checksums.txt` 核对。

每个仓库都在 `keel.toml` 里钉住所用的版本（`[keel] version = "1.6.0"`）。PATH 上的其他版本会切换到这个版本运行，做法同 `GOTOOLCHAIN=auto` 与 bazelisk：从 Release 安装，核对 `checksums.txt`，然后运行。结论不会取决于 PATH 上碰巧是哪个 keel。`KEEL_TOOLCHAIN=local` 表示不下载。

## 开始一个项目

```bash
mkdir demo && cd demo
keel init --name demo --stack cargo       # 预设：cargo、go、bun、vitest、jest、pytest
keel new feat skeleton
```

已有项目用 `keel adopt --stack <预设>`。它只补上缺的东西（`keel.toml`、卡模板、手册 `docs/KEEL.md`、hooks），并把采用 keel 之前的卡冻结进存量清单。这个清单只能缩短，新卡必须合规。

### 典型任务卡工作流

```bash
keel new fix parser-crash                          # 1. 开卡（开卡提交即完成定义的冻结点）
keel snapshot tests/parser_test.go                 # 2. 把失败测试保存为保留的 RED 快照
# ……实现修复……
keel verify-red docs/tasks/fix-parser-crash.md     # 3. 复验「先红后绿」（或故障补丁）
keel gate --record docs/tasks/fix-parser-crash.md  # 4. 跑全量 gate + 防弱化检查，回执绑定到被测树
git commit                                         # 5. pre-commit 校验 lint、冻结、文档、边界与 guard
git push                                           # 6. pre-push 同步关联证据 ref；远端 CI 跑 `keel ci`
```

## keel 检查什么

| 命令 | 检查的声明或管理的对象 |
|---|---|
| `verify-red <卡>` | 「这个测试修复前是红的」：在 RED commit 的临时 worktree 里重跑（必须红），再在当前工作树里跑（必须绿）；设了 `repeat = N` 时每次都必须一致。编译/加载错误、跳过或选中 0 个测试、超时、崩溃、退出码和报告对不上，都不算红。整张卡通过后在 `refs/keel/verified/` 留记录，卡未全部验证前不能进入 `awaiting-author` 或 `done`。 |
| `verify-red`（故障补丁） | 「测试真能抓住这个 bug」：把卡里的 `keel-inject` 补丁（只能改产品代码，不能改测试）打到 HEAD 上，测试必须变红。上下文挪位或文件移动时，会在补丁能打上的提交上提交故障再三方合并到 HEAD；代码已被重写时如实报告，不去猜。 |
| `snapshot <路径…>` | 在不打扰当前分支的情况下，把 `HEAD` 加上指定路径提交成一条保留在 `refs/keel/red/` 下的 RED 快照。 |
| `audit-red` | 每条 `RED:` 声明（存量卡也算）指向的 commit 都仍在且已钉在 `refs/keel/red/` 下。 |
| `freeze-check` | 「完成定义没有放宽」：与开卡提交对比，判据只能增加；要修改必须记录并经作者确认。 |
| `assert-guard` | 「没有弱化测试」：在 diff 里查删掉的断言、新增的 skip/only、测试里的早退出、`__eq__` 覆盖及被删测试文件。移动过的测试与原内容比较，调整目录不误报；移出 `tests.paths` 等同于删除。`--card` 从开卡提交比起，在主干上同样有效。 |
| `gate --record <卡>` | 「全部检查通过」：直接读每步退出码，要求真正执行的测试数 > 0，并列出失败测试名。配置了 `retries` 时只单独重跑失败测试（cargo 按具体 target 限定作用域）：每次重跑都通过的记为偶发并写入回执，仍失败的是真失败。`--record` 还会执行 `assert-guard --card`，并将被测树提交到 `refs/keel/gate/`；收尾时回执的树必须匹配当前要关闭的树（`unbound` 中的收尾说明/文档不会让回执过期）。卡只在收尾提交判定一次，合并分支不会重判已关闭的卡。`--staged` 在临时 worktree 里只测已暂存的 index。 |
| `replay [--since REV]` | 「测试仍然抓得住曾经抓住的每个故障」：把每张卡的 `keel-inject` 故障补丁重新打到 HEAD 上，必须红。 |
| `mutate [--base B]` | 只针对本次 diff 改动过的代码运行已配置的变异测试工具。 |
| `ci [--base REV]` | 「进了分支的东西都被证明过，无论是谁推的」：不重跑测试，直接依据 `keel sync` 共享的证据，用与 hook 相同的规则在每张收尾卡各自的提交上判定 `REV..HEAD`。分支 rebase 后只要 diff 除行号外完全一致（空白照算），回执仍有效；解决过冲突或改过代码须重跑 gate；直接在主干收尾仍要求恰好是测过的树。 |
| `sync` | 与远端交换可共享的 `refs/keel/*` 证据（验证记录、保留 RED、故障来源，以及剥离了未跟踪文件的收尾记录）。只推送被推送的卡所引用的 ref，自动跳过远端已有的 ref，且按内容命名，队友间无需合并。 |
| `status [--worktrees]` | 列出进行中卡片各自的交接说明（写在卡里，而非所有分支争抢的共享日志）以及其他 worktree 也在改的文件；`--worktrees` 列出所有 worktree 并标出已合并且干净的。 |
| `worktree add\|clean` | `add <路径> [rev] [-b 分支] [--seed p1,p2 \| --no-seed]` 新建 worktree，并按需以写时复制（CoW）克隆 `[worktree] seed` 配置的路径（不支持时跳过，绝不退化为全量拷贝）。`clean [--apply] [--delete-branch]` 默认干跑列出已合并、干净、未加锁的 worktree；加 `--apply` 安全移除（不用 `--force`）。 |
| `cache status\|clean` | 查看 `.keel/cache` 磁盘占用并清理过期或超预算条目（默认干跑，`--apply` 才删除）。`[cache]` 可配 `max_age_days`（默认 14 天）、`max_size_mb`（默认 10 GiB）与 `keep` 进行自动定时回收。 |
| `lint`、`check-docs`、`check-boundaries` | 卡的结构与收尾证据；文档预算、链接、地图过期路径、决策编号唯一、注册表、词表；正则级架构边界。 |

keel 认的是**测试的输出格式，而不是具体工具**：能用结构化输出（`go test -json`、JUnit XML）就不解析文本，只有在没有稳定结构化格式的地方（cargo、bun）才解析文本。完整手册见 [template/docs/KEEL.md](template/docs/KEEL.md)。

## Git Hooks 与执行保障

- **Git Hooks（`keel hook`）**：`pre-commit` 针对已暂存的 index 运行快速检查（`lint`、`freeze-check`、`check-docs`、`check-boundaries`、`assert-guard`）；`pre-push` 自动同步关联证据 ref（从不阻断推送），并在推送主干时提醒清理已合并且干净的 worktree；`commit-msg` 检查 Conventional Commits。
- **进程隔离、全树回收与超时**：`gate` 和 `verify-red` 的每个子进程都在独立会话（脱离 `/dev/tty`）中运行并带有运行令牌，步骤结束、超时或中断时不仅清理子进程组，也回收 `setsid`/`setpgid` 逃逸的孙进程与临时目录。步骤受总时长（`timeout_s`，默认 1800 秒）与无输出静默（`idle_timeout_s`，默认 600 秒）双重保护，`[sync] timeout_s`（默认 120 秒）防止远端卡死拖住 `git push`。
- **流式日志、心跳与并发**：`gate` 实时流式写入 `.keel/logs/` 并在长耗时步骤中输出进度心跳，自动并发运行只读前置检查与连续的 `parallel = true` 步骤（回执顺序不变），同时自动回收旧日志与 `.keel/cache`。检测到 `huacnlee/cargo` 时自动跳过隔离 `[red].env` 中的 `CARGO_TARGET_DIR`，并提供 `KEEL_CACHE` / `{cache}` 给非 Cargo 缓存使用。

## 参照了哪些项目，各借鉴了什么

| 项目 | keel 借鉴的内容 |
|---|---|
| [lefthook](https://github.com/evilmartians/lefthook)、[prek](https://github.com/j178/prek) | 跨语言的开发工具做成一个不依赖运行时的静态二进制。prek 正是为了摆脱 pre-commit 的 Python 依赖而重写的，和 keel 放弃 Python 是同一个理由。 |
| [mise](https://mise.jdx.dev/dev-tools/backends/github.html) / [aqua](https://aquaproj.github.io/docs/) | 每个仓库钉住工具版本，从 GitHub Release 安装；产物命名为 `<名>_<版本>_<os>_<arch>.tar.gz`。 |
| [git-test](https://github.com/mhagger/git-test) | 测试结果按被测的树而不是按 commit 记录，并存放在仓库里。 |
| [git-appraise](https://github.com/google/git-appraise)、[beads](https://github.com/steveyegge/beads) | 存在 git ref 里的数据用显式命令交换，不改远端的默认 refspec。 |
| `git cherry` / `git patch-id` | rebase 过的改动按去掉行号的 diff 认，而不是按提交或树（keel 另外把 patch-id 忽略的空白也算进去）。 |
| [towncrier](https://github.com/twisted/towncrier)、GitLab 的 [changelog 方案](https://about.gitlab.com/blog/solving-gitlabs-changelog-conflict-crisis/) | 所有分支都在追加的文件几乎每次合并都冲突：每个改动有自己的位置（keel 里就是卡）。 |
| [log4brains](https://github.com/thomvaill/log4brains)、[MADR#28](https://github.com/adr/madr/issues/28) | 递增的决策编号会在分支之间撞号；编号用 slug，只检查唯一。 |
| [Go toolchains](https://go.dev/doc/toolchain)、bazelisk | PATH 上的二进制运行仓库钉住的版本，必要时下载并校验。 |
| Gradle test-retry、Playwright | 只重跑失败的测试；重试通过了，第一次的失败也要记下来；大量失败时不重试。 |
| [regression-witness](https://github.com/qjf1597300-cloud/regression-witness) | 用 JUnit XML 而不是文本来判定修复前后的结果；退出码必须和报告一致；多次运行必须一致；缺失、跳过、执行出错的测试都不算证据。 |
| SWE-bench 的 FAIL_TO_PASS | 一个修复的证据，是指定的测试在修复前失败、修复后通过。 |
| [testscript](https://github.com/rogpeppe/go-internal)（go-internal） | keel 自己的端到端测试写成脚本化的场景仓库，和 Go 团队测试 `go` 命令的方式一样。 |
| xeno 的 `verify-red.ts` | keel 的原型：在临时 worktree 里重跑 RED 声明、把快照钉在 ref 下、严格校验 bun 的测试摘要。它的测试都移植成了 keel 的场景。 |

卡片格式背后的设计原则见 [template/docs/PRINCIPLES.md](template/docs/PRINCIPLES.md)，来源包括大规模形式化验证的经验、长时 agent harness 的实践，以及对 reward hacking 的研究。

## 目录

```
cmd/keel/            二进制入口
internal/keel/       各项检查；testdata/script/*.txtar 是端到端场景
internal/selfmut/    逐条改坏检查，要求测试能发现
template/            `keel init` 写入的内容（嵌在二进制里）
  presets/           各技术栈的 keel.toml 预设
scripts/release.sh   交叉编译、生成校验和、发布 Release（没有 CI）
keel.toml            keel 用自己检查自己的仓库
```

## 开发 keel

```bash
go test -race ./...           # 单元测试 + 场景仓库
go run ./internal/selfmut     # 每一项检查，被删掉时都必须有测试发现
keel gate                     # 本仓库自己的 gate
scripts/release.sh 1.6.0 --publish
```

新增或修改检查时，要同时加一个「抓到违规」的场景和一个「干净输入能通过」的场景，再在 `internal/selfmut` 里加一个对应的变异体。
