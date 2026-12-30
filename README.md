<div align="center">

# looper

**面向多语言 AI Coding Agent 的确定性闭环执行底座（Execution Harness）**

*Write Code. Pass Every Gate. Ship with Confidence.*

[![Go](https://img.shields.io/badge/Go-1.25.5%2B-00ADD8?style=flat-square&logo=go)](https://go.dev/)
[![MCP](https://img.shields.io/badge/MCP-stdio%20Server-6E56CF?style=flat-square)](https://modelcontextprotocol.io/)
[![Agents](https://img.shields.io/badge/BYOA-Claude%20%7C%20Codex%20%7C%20Gemini%20%7C%20Antigravity%20%7C%20Cursor-10B981?style=flat-square)](#supported-agents)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg?style=flat-square)](LICENSE)

**一个零重型外部依赖的跨平台 Go 单二进制工具（CLI + stdio MCP 双模式）。**  
底层由统一的 **Blueprint 执行引擎（`pkg/dag`）** 与 **确定性门禁引擎（`pkg/gate`）** 驱动：既支持零蓝图成本的单任务闭环（`looper run <task>` / MCP 内循环），也支持多节点写集合互斥并发调度（`looper blueprint`）。

[核心思想](#核心思想硬约束与软约束分层) • [核心能力](#核心能力) • [多阶段门禁与回滚](#多阶段门禁与回滚) • [Blueprint 工作流](#blueprint-工作流looper-blueprint) • [交付报告](#确定性无建议交付报告looper-report) • [快速开始](#快速开始) • [双模式运行](#双模式运行cli--mcp) • [对冲审查](#提示词与命令对冲审查looper-audit)

</div>

---

## 核心思想：硬约束与软约束分层

```text
[前置准备] 意图收敛 ──▶ 规范与蓝图 (SPEC / BLUEPRINT) ──▶ looper (统一 Blueprint 闭环交付)
                                                                │
        ┌───────────────────────────────────────────────────────┴───────────────────────┐
        ▼                                                                               ▼
  [代码层硬约束]                                                                  [会话层软约束]
  • 前置文档准入 (required_docs)                                                  • 不要向用户提问，自主决策
  • SHA-256 防篡改 + Go AST 签名锁与反作弊                                        • 沿用代码本身风格
  • 错误指纹去噪熔断 (CIRCUIT_TRIPPED)                                            • 最小改动，不增无谓抽象
  • 原子状态落盘 + 阶段入口回滚 + changes.patch 备份                              • 只关心分配到的任务 (+ 用户 AGENTS.md)
  • Kahn DAG + 写集合不相交并发调度 + merge_policy                                • 确定性无建议交付报告 & 防坑蒸馏
  • Agent CLI 预检 + 合入终审卡口 (cleanup --merge)
```

---

## 核心能力

1. **门禁防篡改与 Go AST 反作弊（`pkg/gate`）**：
   - **不变量 I1（门禁不可篡改）**：任务初始化时对受保护文件（`SPEC.md`、`DESIGN.md`、`TEST_PLAN.md`、`*_test.go` 等）持久化 SHA-256 基线（`.loop/state/<task>/protected_hashes.json`）；门禁执行前验签，若发现修改或删除直接判失败并自动通过 `git checkout -- <file>` 还原。
   - **新增测试文件默认放行**：默认 `gates.protect_new_files: false`，允许新增测试；显式开启时，`blueprint validate` 与调度器会预检 `write_set` 与 `allow_empty_tests` 是否构成死锁。
   - **AST 导出签名锁定与反作弊**：基于标准库 `go/parser` + `go/ast` 持久化导出 `interface`/函数/方法签名基线（`ast_signatures.json`），拦截删除或修改既有导出签名，并阻断残留 `panic("TODO")`、`t.Skip()`/`t.Skipf()`/`t.SkipNow()` 及新增 `//nolint`。
2. **错误等价类去噪熔断与原子状态协议（`pkg/gate`、`pkg/state`、`pkg/mcp`）**：
   - 剥离报错日志中的时间戳、`0x...` 内存地址与耗时后计算 SHA-256 前 8 字节指纹；**连续 3 次同指纹报错**或**连续 2 次受保护文件篡改**触发 `CIRCUIT_TRIPPED`。
   - **不变量 I3（状态原子落盘）**：`evidence.json`、`run.json` 与提示词/蓝图写入均采用“同目录临时文件 + `Sync` + `os.Rename`”原子替换。
   - **MCP 协议纯净**：`loop_verify` 透出 `circuit_status`、`breaker_state`、`current_phase` 与 `phase_transition`；日志严格定向 `os.Stderr`，保证 `os.Stdout` 仅输出纯净 JSON-RPC。
3. **统一 Blueprint 执行引擎（`pkg/dag`、`cmd/blueprint.go`、`cmd/run.go`）**：
   - **单任务入口**（`looper run <task>`）在内部隐式转换为单节点 Blueprint（`merge_policy: manual`、`verify_first: true`、保留原始任务名与 `loop/<task>` 分支）。
   - **显式 Blueprint**（`looper blueprint {init,validate,plan,run,status,resume,cleanup}`）支持内置模板、静态校验、并发波次预览、状态持久化（支持自定义 `--state-dir`）、断点续跑与集成分支人工合入。
4. **奖励轨迹落盘与对比蒸馏（`pkg/state`、`pkg/audit`、`pkg/report`）**：
   - 每次门禁运行后向 `.loop/state/<task>/trajectory.jsonl` 追加奖励记录（`1.0` 通过 / `0.0` 普通失败 / `-1.0` 篡改或回滚熔断），并从 `失败 → 成功` 轨迹对中自动蒸馏去重的防坑规则摘要。

---

## 多阶段门禁与回滚

Go、Node、Python 和 Rust 预设生成 `unit`、`mock`、`smoke`、`e2e` 四个阶段。`generic` 预设使用 `make test`，只运行 `unit`。显式配置 `gates.stages` 时按列表执行，列表为空时回退到 `gates.test_cmd`。

```yaml
agents:
  timeout_sec: 600
gates:
  timeout_sec: 120
  lint_cmd: "go vet ./..."
  protect_new_files: false
  required_docs:
    - ".loop/SPEC.md"
    - ".loop/DESIGN.md"
    - ".loop/TEST_PLAN.md"
  stages:
    - name: unit
      cmd: "go test -v -count=1 ./..."
      continue_on_fail: false
      # allow_empty: false  # 默认开启防空跑检测，拦截 [no test files] 等假绿输出
    - name: mock
      cmd: "go test -v -tags=mock -count=1 ./..."
      continue_on_fail: true
    - name: smoke
      cmd: "go test -v -tags=smoke -count=1 ./..."
      continue_on_fail: true
    - name: e2e
      cmd: "go test -v -tags=e2e -count=1 ./..."
      continue_on_fail: false
```

- **阶段入口快照**：进入每个阶段前记录 `EntryCommit`，阶段通过自动 `Checkpoint` 并推进下一阶段。
- **独立轮次配额**：每个阶段独立享有 `max_rounds`（默认 5 轮，计入首次验证），持久化在 `.loop/state/<task>/evidence.json`。
- **回滚策略**：普通任务默认启用 `stop_on_same_error` 与 `rollback_on_regression`；显式 Blueprint 节点默认关闭这两项，可通过节点字段 `stop_on_same_error` / `rollback_on_regression` 按需开启。
- 连续三次同指纹或连续两次篡改触发的熔断优先停止，高于 `continue_on_fail`。

---

## Blueprint 工作流（`looper blueprint`）

多模块任务或需要完整生命周期控制的工作流统一通过 `looper blueprint` 管理（详细操作与实验指南见 [docs/BLUEPRINT_GUIDE.md](docs/BLUEPRINT_GUIDE.md)，示例蓝图见 [examples/BLUEPRINT.yaml](examples/BLUEPRINT.yaml)）：

```bash
# 1. 从内置模板生成 Blueprint（--list-templates 查看全部模板）
looper blueprint init --template parallel-modules --name rate-limiter

# 2. 校验 Schema、环检测、base_branch、required_docs 与 protect_new_files 死锁
looper blueprint validate BLUEPRINT.yaml

# 3. 预览拓扑顺序、并发波次、写集合串行冲突与预检告警
looper blueprint plan BLUEPRINT.yaml

# 4. 执行（支持 --merge-policy auto|manual、--fail-fast、--max-concurrency、--state-dir）
looper blueprint run BLUEPRINT.yaml --agent codex --merge-policy manual

# 5. 查看运行态 / 断点续跑 / 合入并清理
looper blueprint status rate-limiter
looper blueprint resume rate-limiter --agent codex
looper blueprint cleanup rate-limiter --merge
```

关键特性：
- **内置模板**：`single-stage`、`multi-stage`、`parallel-modules`、`refactor-fuzz`（均默认写入 `merge_policy: manual`）。
- **节点 `stages` 与 `gate_cmd`**：二选一声明；单阶段可用 `gate_cmd`，多阶段用 `stages`。
- **Kahn 拓扑排序与不变量 I2**：显式检测环并返回 `ErrCycleDetected`；并发派发的节点严格满足 $W(u) \cap W(v) = \emptyset$（含目录前缀重叠检测）。
- **两种 `merge_policy`**：
  - `auto`（显式 `BLUEPRINT.yaml` 缺省值）：节点通过后直接合入当前分支并归档清理；失败时保存 `changes.patch` 并归档清理。
  - `manual`（`looper run <task>` 隐式蓝图固定值）：单任务保留 `loop/<task>` 分支；多节点蓝图创建临时集成分支 `loop/<name>` 承接节点合入（下游节点自动从该集成分支派生），不修改主分支，待 `blueprint cleanup <name> --merge` 审阅合入；Agent 失败或超时时保留 worktree 与 `pending_resume` 以供续跑。
- **失败隔离（`fail_fast`）**：默认 `true`（任一节点失败立即取消其他运行中节点）；设为 `false` 时仅跳过失败节点的下游依赖，独立节点继续完成。该配置会持久化至 `run.json` 并在 `blueprint resume` 时恢复。
- **终态钩子（`post_run`）**：可在 `.loop/config.yaml` 或 `BLUEPRINT.yaml` 顶层配置独立终态命令（如对接外部 `evaluator`）。无论终态为 `passed` / `failed` / `paused`，均在主仓库执行一次且绝不触发 Agent 重试；默认 Advisory 观测模式，显式设置 `fail_on_error: true` 或 `min_score > 0`（解析 stdout JSON 中的 `final_score`）时才返回非 0。
- **写集合校验**：声明了非空 `write_set` 的节点在门禁阶段校验变更文件是否越界（越界记录 `failure_kind="write_set"`）。
- **空测试提示**：节点可用 `allow_empty_tests: true`（兼容旧别名 `allow_empty: true`）放行零测试执行。
- **节点重跑保护**：仅在分支已合入 `HEAD` 或仅多出一次空初始快照且工作树完全干净时才重置重建 DAG 工作树；有未提交/未跟踪/忽略文件或未合入提交时保留现场并报错。

---

## 确定性无建议交付报告（`looper report`）

流水线结束时自动生成 `.loop/state/<task>/REPORT.md`（也可手动执行 `looper report --task <name> [--json]` 或调用 MCP `loop_report`）：

- **零 LLM 参与**：全部数据来自 `.loop/config.yaml`、`evidence.json`、`trajectory.jsonl`、`.loop/SPEC.md` 与 Git 历史。
- **内容结构**：
  1. **总体完成情况**：完成率与各阶段状态表；
  2. **需要人工干预的决策项**：对应功能、阻塞/回滚原因、是否涉及基线前历史文件及最近提交、错误尾行摘要（**不含任何修复建议**）；
  3. **防坑规则摘要**：从 `trajectory.jsonl` 的 `失败 → 成功` 轨迹对中去重蒸馏。

---

## Supported Agents

| 运行模式 | 适用工具 | 接入方式 | 典型场景 |
| :--- | :--- | :--- | :--- |
| **内循环模式（MCP Server）** | Antigravity、Cursor、Claude Code、Gemini CLI、Windsurf | `looper mcp --dir <目标仓库>` | 日常对话开发，通过 `loop_workflow` 注入规范，改完后调 `loop_verify` |
| **外循环模式（Headless CLI）** | `claude`、`codex`、`gemini`、`agy`（别名 `antigravity`） | `looper run <task>` / `looper blueprint run <path>` | 单任务或跨模块并发无人值守交付，执行前自动校验 Agent CLI 可执行性 |

---

## 快速开始

使用 Go 1.25.5 或更高版本安装（所有命令支持 `--dir` / `-C <项目根目录>`）：

```bash
go install github.com/artisticbones/workflows/cmd/looper@latest
looper init --lang auto
```

1. 填写初始化生成的 `.loop/SPEC.md`，并准备非空的 `.loop/DESIGN.md` 和 `.loop/TEST_PLAN.md`（或在 `.loop/config.yaml` 的 `gates.required_docs` 中指向已有文档）。
2. 确认语言预设与测试命令。空项目自动探测可能选中 `generic`（`make test`）。
3. 使用 `run` / `start` / `blueprint run` 前确保 Git 仓库已有提交。

```bash
looper doctor --json
looper run feat-order --agent codex
looper report --task feat-order
git diff HEAD...loop/feat-order
looper cleanup feat-order --merge
```

> `init` 默认保留已有文件；`init --force` 会覆写 `.loop/` 下的 `config.yaml`、`SPEC.md` 和 `AGENTS.md`。

### 命令速查

| 命令 | 作用与影响 |
| --- | --- |
| `init` | 初始化 `.loop/config.yaml`、`SPEC.md`、`AGENTS.md` |
| `doctor` | 检查 Git、配置、前置文档、测试程序与 Agent CLI 可用性 |
| `audit` | 只读审查 `AGENTS.md`、`SKILL.md`、`SPEC.md`、`config.yaml` 的语义对冲（`--prompt-only` 仅输出提示词） |
| `start <task>` | 从当前 `HEAD` 创建任务分支 `loop/<task>` 与隔离工作树 |
| `verify --task <task>` | 执行单次门禁验证（支持 `--stage`、`--json`）；找不到任务工作树时在项目目录运行且不自动回滚/提交 |
| `run <task>` | 隐式构造单节点 Blueprint（`merge_policy: manual`、`verify_first: true`）并执行；支持 `--agent` |
| `run --blueprint <path>` | 兼容别名：委托给 `looper blueprint run <path>`（保留 `--fail-fast` 与 Agent 预检） |
| `blueprint init [path]` | 从内置模板生成 Blueprint YAML（`--template`、`--lang`、`--name`、`--force`、`--list-templates`） |
| `blueprint validate <path>` | 校验 Schema、环检测、`base_branch`、`required_docs`、`protect_new_files` 死锁（支持 `--json`） |
| `blueprint plan <path>` | 预览拓扑顺序、并发波次、写集合串行冲突与预检告警（支持 `--max-concurrency`、`--json`） |
| `blueprint run <path>` | 调度执行 Blueprint（支持 `--agent`、`--merge-policy`、`--fail-fast`、`--max-concurrency`、`--state-dir`） |
| `blueprint status [name]` | 查看蓝图运行态（默认 `.loop/state/blueprints/<name>/run.json`，支持 `--state-dir`、`--json`） |
| `blueprint graph <name\|path>` | 以拓扑图展示蓝图依赖与任务进度（支持 `--format ascii\|mermaid\|json`、`--json`、`--watch <dur>`、`--max-concurrency`、`--state-dir`） |
| `blueprint resume <name>` | 跳过已通过节点，拒绝 `merged`/`cleaned` 终态，恢复 `fail_fast` 并从 `pending_resume` 续跑（支持 `--state-dir`） |
| `blueprint cleanup <name>` | 可选合并集成分支 `loop/<name>`（`--merge`）并清理残留工作树/分支（支持 `--force`、`--state-dir`） |
| `report --task <task>` | 生成或刷新交付报告（活动工作树无证据时读取最近一次归档） |
| `cleanup <task> --merge` | 校验合入条件，按 `verified_commit` 合并到当前分支并清理工作树与分支 |
| `mcp` | 启动 stdio MCP 服务 |

`verify` 对 `PASS`、`STAGE_PASSED`、`STAGE_ROLLED_BACK` 返回退出码 0，对 `RETRY`、停止决策或运行错误返回 1。

## 双模式运行（CLI + MCP）

### 模式 A：MCP Server（日常对话开发）

多项目配置（`~/.codex/config.toml`）：

```toml
[mcp_servers.looper]
command = "looper"
args = ["mcp"]
```

每次调用可传 `project_dir`（项目根目录绝对路径），或在客户端仅返回唯一本地 Root 时省略。固定单项目时传 `--dir <仓库>`。

暴露能力：
- **Tools**：`loop_doctor`、`loop_start(task_name)`、`loop_verify(task_name, stage?)`、`loop_report(task_name)`、`loop_cleanup(task_name, merge, force)`
- **Prompt**：`loop_workflow(agents_file?)`

### 模式 B：终端无人值守

```bash
# 单任务
looper run feat-order --dir /path/to/target-project --agent codex
looper report --dir /path/to/target-project --task feat-order
looper cleanup feat-order --dir /path/to/target-project --merge

# 多模块 Blueprint
looper blueprint run BLUEPRINT.yaml --dir /path/to/target-project --agent codex --merge-policy manual
looper blueprint cleanup my-blueprint --dir /path/to/target-project --merge
```

---

### 超时、恢复与数据布局

- `gates.timeout_sec` 限制每条门禁命令（默认 120 秒）；`agents.timeout_sec` 限制每次 Agent 调用与审查（默认 600 秒）；`post_run.timeout_sec` 限制终态钩子（默认 120 秒）。
- 新任务默认创建在 `.loop/worktrees/<task>`（可通过 `sandbox.worktree_dir` 配置相对/绝对路径，设为 `..` 兼容 `../wt-<task>`）。
- 蓝图运行态与单任务执行态统一持久化于 `.loop/state/blueprints/<name>/run.json`（可通过 `--state-dir` 自定义），包含 `schema_version`、`max_concurrency`、`total_duration_ms`、`rule_snapshot_hash`、`rule_hashes` 与可选 `post_run` 结果。
- `evidence.json` 额外以 `omitempty` 方式记录每轮 `gate_duration_ms`、`agent_duration_ms`、`agent_exit_code`、`prompt_bytes`、`stdout_bytes`、`stderr_bytes` 及执行级 `agent_model`、`duration_ms`、`total_*_bytes` 与规则快照哈希，向后兼容既有状态与归档。
- 清理任务工作树前自动归档到主仓库 `.loop/state/<task>/runs/<UTC 时间戳-随机后缀>/`（含 `evidence.json`、`REPORT.md`、`report.json`、`protected_hashes.json`、`ast_signatures.json`、`trajectory.jsonl`、`prompt_*.md`、失败备份 `changes.patch` 与清理结果 `cleanup.json`）。
- 进度日志以 UTC logfmt 写入 `stderr`（Agent 与门禁每 30 秒输出耗时与工作区变更数），`stdout` 保留给命令结果、`--json` 与 MCP 协议。
- 暂停期间请勿用 `verify` 查看进度，它会实际执行验证并清除 `pending_resume`。

### 故障排查

| 现象 | 检查位置与处理 |
| --- | --- |
| 配置路径出现 `.loop/.loop` | 将 `--dir` 指向项目根目录 |
| `required_docs` 缺失 | 核对相对路径、文件名与非空内容 |
| `agent ... is not executable` | 检查 `PATH` 或通过 `--agent` / `agents.default` 指定已安装的 CLI |
| `protect_new_files=true` 报 `config conflict` | 节点 `write_set` 内无既有测试文件；放宽 `allow_empty_tests: true` 或先提交基线测试 |
| 需要调整既有测试契约 | 受不变量 I1 保护，请先在基线分支人工更新并提交 `SPEC.md` 与测试，再启动新任务 |
| Agent 暂停 | 查看终端错误、`pending_resume.reason` 与 `prompt_file`；单任务重跑 `looper run <task>`，蓝图执行 `looper blueprint resume <name>` |
| `PASS` 后主目录未出现代码 | 单任务在 worktree 查看报告后执行 `looper cleanup <task> --merge`；`manual` 蓝图执行 `looper blueprint cleanup <name> --merge` |
| Windows 运行 `go test -race` 报 TSan `error code: 87` | 使用 `make test-race` 或附带 `-ldflags="-extldflags=-Wl,--disable-high-entropy-va,--disable-dynamicbase"` |

## 提示词与命令对冲审查（`looper audit`）

在执行前汇总 `SessionGuidelines`、`AGENTS.md`、`SKILL.md`、`SPEC.md` 与 `.loop/config.yaml`，在独立空临时目录调用 `agents.audit_commands` 配置的只读 CLI 进行语义对冲审查：

```bash
looper audit --dir /path/to/your-project --agent codex
looper audit --dir /path/to/your-project --include-global-skills
looper audit --dir /path/to/your-project --prompt-only
```

---

## 目录结构

```text
.
├── cmd/
│   ├── looper/main.go  # 二进制入口 (go install .../cmd/looper -> looper)
│   └── *.go            # Cobra 参数解析薄壳 (init/doctor/audit/start/verify/run/blueprint/report/cleanup/mcp)
├── internal/
│   ├── executil/       # 跨平台进程组与整棵进程树终止 (proc_unix.go / proc_windows.go)
│   └── runlog/         # stderr UTC logfmt 日志与定时进度心跳
├── pkg/
│   ├── config/         # .loop/config.yaml、PostRunConfig、规则快照哈希、多语言预设与共享 SessionGuidelines
│   ├── state/          # 原子状态落盘（含遥测字段）、轨迹 jsonl 与归档
│   ├── sandbox/        # Git Worktree 沙箱、集成分支、防篡改还原、SavePatch 与进度探针
│   ├── gate/           # 多阶段门禁（含耗时统计）、错误指纹熔断、SHA-256 防篡改、Go AST 反作弊与 Doctor
│   ├── dag/            # 统一 Blueprint 执行引擎（Schema、模板、run.json、Plan、Kahn DAG、post_run 钩子与单任务转换）
│   ├── report/         # 确定性无建议交付报告与失败→成功防坑规则蒸馏
│   ├── adapter/        # 外部无头 Agent CLI 适配器（含 ExecuteWithMeta 遥测采集）
│   ├── audit/          # 只读语义对冲审查
│   └── mcp/            # stdio MCP Server（5 工具 + loop_workflow Prompt）
├── examples/           # BLUEPRINT.yaml 教学样例
├── docs/               # ARCHITECTURE.md、BLUEPRINT_GUIDE.md
├── AGENTS.md           # 本仓库开发与测试规范
└── Makefile            # build / test / test-race / fuzz / vet / cross-build / verify-all
```

---

## License

本项目基于 [MIT License](LICENSE) 开源。
