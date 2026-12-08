# AGENTS.md

{{PROJECT_NAME}}：⟨一句话：这是什么、为谁、最硬的约束是什么⟩。

本文件是 agent 指引的**唯一入口**，是地图不是百科（上限见 `keel.toml` 的 `docs.agents_max_lines`）。
常驻规则写这里；专题规则写 `docs/PLAYBOOK.md`；能机械检查的规则写成检查，不写成散文。
`CLAUDE.md` 只 import 本文件，不另写规则。设计依据见 `docs/PRINCIPLES.md`。

## 会话开始

1. `keel status` + `git log --oneline -15`。
2. 动手前跑一次 `keel gate`，确认起点是绿的；起点就红先报告，不在红基线上叠改动。
3. 找到当前的卡；没有卡就先开卡。

## 命令

- 全部检查：`keel gate`；收尾写回执：`keel gate --record docs/tasks/<卡>.md`
- 开卡：`keel new <type> <slug> [--light]`
- 验证 RED：`keel verify-red docs/tasks/<卡>.md`
- 防弱化测试：`keel assert-guard --card docs/tasks/<卡>.md`
- 发版前复演故障：`keel replay --since <上个 tag>`
- 清理已合并 worktree：先 `keel worktree clean`（干跑），确认后加 `--apply --delete-branch`
- 完整手册：`docs/KEEL.md`

**完成** = 本卡 `gate --record` 全绿 + 本卡 `verify-red` 通过 + author 类检查由作者确认。前两项在进入 `awaiting-author` 前就要齐。

## 边界

### Never（违反即返工）

- 为了让任务通过而放宽完成定义、删除或弱化断言、加 skip、改阈值；达不到就停下报告
- 把模型的陈述当证据；「看起来对」「日志里有 passed」都不算，只认退出码与计数
- 手改生成物或快照；只用生成器重生成，然后读 diff
- 无界资源：没有上限的队列、缓冲、缓存、重试；没有超时的等待。上限常量集中定义并带 why
- 把秘密（token、密码、私钥、内网地址）写进代码、日志、错误信息、测试夹具或文档
- 把原始验证日志、完整命令输出、截图提交进仓库（卡里只记命令、退出码、计数、断言原文）
- `git add -A` / `git add .`；push、force push、amend 非本会话创建的提交
- 拷贝许可证不兼容的代码；引用宽松许可证的代码时登记出处

### Ask first（先与作者讨论）

- 推翻 `PLAN.md` 里的已定决策；改目标、非目标或里程碑的退出条件
- 新增依赖；改外部契约（协议、API、存储格式、配置格式）的语义
- 改预算、阈值、上限的数值
- 任何破坏性或不可逆操作；推送、发布、改远端

### Always

- **一次一卡，卡先于代码。** 开卡提交（卡 + 新的红测试）即冻结点；之后完成定义只能加严，改动须在卡的 `## 修订` 说明原因并由作者确认。
- **先红后绿。** 行为改动必须有 `RED: <commit> <过滤串>` 或 `keel-inject` 故障补丁，并由 `verify-red` 复验。
- **退出码直接读，不经管道。** 管道里用 `set -o pipefail`；测试计数必须符合预期。
- **检查器也是代码。** 新增或修改检查规则，先故意违规一次确认它会红。
- **不变量写下来。** 新不变量登记到 `docs/INVARIANTS.md`，配 property 测试或断言。
- **假设要对拍。** 对外部系统（OS、内核、第三方 API、模型供应商）的假设写进卡的「环境假设」，动工前先实测对拍。
- **作者可见的改动停在 `awaiting-author`。** 钉几何或调用过 API 的测试，不能证明「看得到、点得到、拖得动」。
- **中途决策先找证据。** 先查高 star 项目、竞品与社区讨论的既有做法，带证据提出；不自行推翻已定决策。
- **同一错误第二次出现：** 能机械化就写成检查；不能的，在 `docs/PLAYBOOK.md` 对应主题补一条「一句话 + 判据」，不写事故叙述。
- **新术语先进 `CONTEXT.md`**，再用于代码、文案、协议字段。
- **提交只暂存显式路径**，提交前 `git status --short` 核对；Conventional Commits，祈使句写 why。
- **会话收尾。** 仓库干净、可构建；当前卡的 `## 交接` 覆盖成最新一条（做了什么 / 卡在哪 / 下一步）。合并并推送到主干后，若提示有已合并且干净的 worktree，跑 `keel worktree clean` 并在回复中列出清单，询问作者是否清理。

## 任务卡

- 位置 `docs/tasks/<type>-<slug>.md`；type ∈ feat fix perf refactor debt docs chore research review release。
- 完整卡用 `TEMPLATE.md`；不改外部契约、不加依赖、改动 ≤ 5 个源文件的修复和清理可用 `TEMPLATE-LIGHT.md`，超出即换完整卡。
- 状态：todo → doing → (blocked | awaiting-author) → done。
- 每条完成定义有稳定编号 `D<n>`，下挂 `- 检：<kind> …`（test / property / inject / cmd / grep / author / measure）。
- 格式与示例：`docs/KEEL.md`、`docs/examples/fix-example.md`。

## 代码风格

- 注释写意图、数据流和为什么这样设计，不复述代码；非显然的约束要能追溯到 PLAN 里的决策或某张卡。
- 常量带 why（存在理由 + 失效后果），并注明数值是实测的还是假设的；假设值要附测量方法。
- 测试名是完整句子，一个测试证明一条契约；边界值必跑 0、1 和上限。
- 新逻辑先问能不能写成纯函数：能，就配 property 测试；不能，就让 I/O 层保持薄。
- 新增依赖要写为什么需要；刻意不引入的东西写为什么不引入。

## 架构速览

⟨依赖方向、分层、热路径的形状。能写成 `keel.toml` 里 `[[boundary.rule]]` 的边界就写成规则，这里只画图。⟩

## 深读地图

| 要做什么 | 先读 |
|---|---|
| 目标、非目标、决策、里程碑 | `PLAN.md` |
| 词表与命名禁区 | `CONTEXT.md` |
| 为什么是这套流程 | `docs/PRINCIPLES.md` |
| 专题操作规则 | `docs/PLAYBOOK.md` |
| 卡片格式与 keel 命令 | `docs/KEEL.md` |
| 已登记的不变量 / 可复用的验证夹具 | `docs/INVARIANTS.md` / `docs/FIXTURES.md` |
| 接续上一个会话 | `keel status`，当前卡的 `## 交接` |
