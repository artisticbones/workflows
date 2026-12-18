<div align="center">

# looper

**面向多语言 AI Coding Agent 的确定性多阶段闭环执行底座（Execution Harness）**

*Write Code. Pass Every Stage. Ship with Confidence.*

[![Go](https://img.shields.io/badge/Go-1.25.5%2B-00ADD8?style=flat-square&logo=go)](https://go.dev/)
[![MCP](https://img.shields.io/badge/MCP-stdio%20Server-6E56CF?style=flat-square)](https://modelcontextprotocol.io/)
[![Agents](https://img.shields.io/badge/BYOA-Claude%20%7C%20Codex%20%7C%20Gemini%20%7C%20Cursor-10B981?style=flat-square)](#supported-agents)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg?style=flat-square)](LICENSE)

**一个零重型外部依赖的跨平台 Go 单二进制工具（CLI + stdio MCP 双模式）。**  
`looper run` 在独立 Git 工作区中运行项目的验证命令，并在 v2 中提供 **SHA-256 防篡改与 AST 反作弊**、**错误指纹去噪熔断与原子状态协议**、**写集合不相交 DAG 多 Worktree 并发调度（`--blueprint`）** 以及 **奖励标签轨迹落盘与防坑规则蒸馏**。

[核心思想](#核心思想硬约束与软约束分层) • [v2 核心能力](#v2-核心升级能力) • [多阶段流水线](#多阶段过关与循环打补丁撤销) • [DAG 并发调度](#dag-并发调度looper-run---blueprint) • [交付报告](#确定性无建议交付报告与对比蒸馏looper-report) • [快速开始](#快速开始) • [双模式运行](#双模式运行cli--mcp) • [对冲审查](#提示词与命令对冲审查looper-audit)

</div>

---

## 核心思想：硬约束与软约束分层

```text
[前置准备 90-99%] grill-me (意图收敛) ──▶ OpenSpec (规范与任务) ──▶ looper (多阶段闭环交付)
                                                                          │
        ┌─────────────────────────────────┬───────────────────────────────┘
        ▼                                 ▼
  [代码层硬约束]                     [会话层软约束]
  • 前置文档准入 (required_docs)     • 不要向用户提问，自主决策
  • SHA-256 防篡改 + Go AST 反作弊   • 沿用代码本身风格
  • 错误指纹熔断 (CIRCUIT_TRIPPED)   • 最小改动，不增无谓抽象
  • 原子状态落盘 + 循环打补丁回滚    • 只关心分配到的任务 (+ 用户 AGENTS.md)
  • 写集合不相交 DAG 多 Worktree 并发 • 确定性无建议交付报告 & 防坑蒸馏
  • 合入终审卡口 (cleanup --merge)
```

---

## v2 核心升级能力

1. **门禁防篡改与 Go AST 反作弊（`pkg/gate`）**：
   - **不变量 I1（门禁不可篡改）**：任务初始化时对受保护文件（`SPEC.md`、`DESIGN.md`、`TEST_PLAN.md`、`*_test.go` 等）持久化 SHA-256 哈希基线（`.loop/state/<task>/protected_hashes.json`）；门禁执行前验签，若发现修改或删除直接判失败并自动通过 `git checkout -- <file>` 还原。
   - **AST 导出签名锁定与反作弊**：基于标准库 `go/parser` + `go/ast` 持久化导出 `interface`/函数/方法签名基线（`ast_signatures.json`），允许新增导出符号、拦截删除或修改既有签名，并直接阻断残留 `panic("TODO")`、`t.Skip()`/`t.Skipf()`/`t.SkipNow()` 及新增 `//nolint`。
2. **错误等价类去噪熔断与原子状态协议（`pkg/loop`、`pkg/state`、`pkg/mcp`）**：
   - 自动剥离报错日志中的时间戳、`0x...` 内存地址与耗时后计算 SHA-256 前 8 字节错误指纹；**连续 3 次同指纹报错**或**连续 2 次受保护文件篡改**即触发 `CIRCUIT_TRIPPED` 中止死循环。
   - **不变量 I3（状态原子落盘）**：`evidence.json` 采用“同目录临时文件 + `Sync` + `os.Rename`”原子替换，避免半截 JSON 损坏，并持久化 `current_phase`、`protected_hashes`、`breaker_state`。
   - **MCP 协议纯净**：`loop_verify` 透出 `circuit_status`、`breaker_state`、`current_phase` 与 `phase_transition` 阶段切换提示；内部错误日志严格定向 `os.Stderr`，保证 `os.Stdout` 仅输出纯净 JSON-RPC。
3. **离散数学化 DAG 并发调度（`pkg/dag`、`cmd/run.go`）**：
   - 支持通过 `looper run --blueprint <path>` 调度多节点任务图（详见下方 [DAG 并发调度](#dag-并发调度looper-run---blueprint)）。
4. **奖励轨迹落盘与对比蒸馏（`pkg/audit`、`pkg/report`）**：
   - 每次门禁运行后向 `.loop/state/<task>/trajectory.jsonl` 追加带标量奖励（`1.0` 通过 / `0.0` 普通失败 / `-1.0` 篡改或回滚熔断）的轨迹记录，并从 `失败 → 成功` 轨迹对中自动蒸馏去重的防坑规则摘要。

---

## 多阶段过关与循环打补丁撤销

Go、Node、Python 和 Rust 预设生成 `unit`、`mock`、`smoke`、`e2e` 四个阶段。`generic` 预设使用 `make test`，只运行 `unit`。显式配置 `gates.stages` 时按列表执行，列表为空时回退到 `gates.test_cmd`。以下为 Go 配置节选。

```yaml
agents:
  timeout_sec: 600
gates:
  timeout_sec: 120
  lint_cmd: "go vet ./..."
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
- **独立轮次配额**：每个阶段独立享有 `max_rounds`（默认 5 轮，计入首次验证）验证额度，持久化在 `.loop/state/<task>/evidence.json`。
- **循环打补丁检测（命中任一条即整阶段撤销回 `EntryCommit`）**：
  1. `PATCH_LOOP_OSCILLATION`：报错 Hash 在本阶段历史中重复出现（覆盖 `A → A` 与 `A → B → A` 震荡）；
  2. `PATCH_LOOP_REGRESSION`：失败用例数不降反升（退化）；
  3. `PATCH_LOOP_SAME_FILES`：连续两轮改动完全相同的这批文件但失败数未下降。
- **高完成度推进**：按默认顺序验证且还有下一阶段时，若被撤销阶段配置了 `continue_on_fail: true`，则撤销该阶段补丁、记入人工决策清单并继续推进后续阶段；否则中止流水线并生成最终报告。

---

## DAG 并发调度（`looper run --blueprint`）

针对可拆分的模块化研发任务，可通过 `BLUEPRINT.yaml` 声明节点依赖、写集合（`write_set`）与门禁命令（示例见 [examples/BLUEPRINT.yaml](examples/BLUEPRINT.yaml)）：

```bash
looper run --blueprint examples/BLUEPRINT.yaml
```

- **Kahn 拓扑排序与环检测**：执行前验证完整依赖图，若存在循环依赖显式返回 `ErrCycleDetected`。
- **不变量 I2（零并发写冲突）**：调度器在任意时刻并发派发的节点集合均严格满足两两写集合不相交 $W(u) \cap W(v) = \emptyset$（包含目录前缀包含检测，例如 `pkg/rule/` 与 `pkg/rule/validator.go` 会自动串行化，而 `pkg/rule/` 与 `pkg/rules/` 不会误判冲突）。
- **多 Worktree 并发与自动合入**：每个就绪节点在独立 Git Worktree 中运行 `gate_cmd`，通过后提交检查点并串行安全合入主分支与清理工作区。
- **节点重跑**时，Looper 可以复用空目录、清理失效登记，或重建位于预期路径的干净工作树。只有分支已合入当前 `HEAD` 或仅多出一次 Looper 空初始快照时，才会重置分支。若有未提交的修改、未跟踪或被忽略的文件、未合入的代码，Looper 会保留现场并报错。普通任务遇到重名仍会停止。

---

## 确定性无建议交付报告与对比蒸馏（`looper report`）

流水线结束（全绿或阻断）时自动生成 `.loop/state/<task>/REPORT.md`（也可随时执行 `looper report --task <name> [--json]` 或调用 MCP `loop_report`）：

- **零 LLM 参与**：全部数据来自 `.loop/config.yaml`、`evidence.json`、`trajectory.jsonl`、`.loop/SPEC.md` 与 Git 历史对象，结果 100% 确定可复现。
- **呈现内容**：
  - **1. 总体完成情况**：完成度百分比（已通过阶段 / 总阶段）与各阶段状态表；
  - **2. 需要人工干预的决策项**：对应功能（提取自 `.loop/SPEC.md` + 失败用例名）、阻塞/撤销原因、**是否涉及历史原因**（基于 Git 校验涉及文件是否在任务基线前已存在及最近历史提交）、失败现场摘要；
  - **3. 防坑规则摘要（失败→成功对比蒸馏）**：若 `trajectory.jsonl` 中存在 `失败(0.0/-1.0) → 成功(1.0)` 轨迹对，自动提取去重的阶段、错误指纹、失败特征与最终修复改动对比。
- **严禁输出建议方案**：人工决策项从结构上不包含任何修复/决策建议，把关键决策权完整留给人工思考。

---

## Supported Agents

| 运行模式 | 适用工具 | 接入方式 | 典型场景 |
| :--- | :--- | :--- | :--- |
| **内循环模式（MCP Server）** | Cursor、Claude Code、Gemini CLI、Windsurf | `looper mcp --dir <目标仓库>` | 日常对话式开发，通过 `loop_workflow` 注入会话指令，改完后调 `loop_verify` |
| **外循环模式（Headless CLI）** | `claude`、`codex`、`gemini` | `looper run <task> --dir <目标仓库>` | 复杂功能 / 重构无人值守挂机，每轮清空上下文防污染 |

---

## 快速开始

使用 Go 1.25.5 或更高版本安装。以下命令在目标项目根目录执行。也可以给命令加上 `--dir <项目根目录>` 或 `-C <项目根目录>`。

```bash
go install github.com/artisticbones/workflows/cmd/looper@latest
looper init --lang auto
```

1. 填写初始化生成的 `.loop/SPEC.md`。默认还需自行准备非空的 `.loop/DESIGN.md` 和 `.loop/TEST_PLAN.md`。已有文档可直接复用，修改 `.loop/config.yaml` 中的 `gates.required_docs`，相对路径从项目根目录解析。
2. 检查测试命令与语言预设。空项目自动检测可能选中 `generic`，使用 `make test` 时需提供对应的 Makefile 目标。
3. 使用 `run` 或 `start` 前确保 Git 仓库已有提交。建议先提交已确认的配置和文档，避免后续合入时与本地修改重叠。

例如，根目录已有两份文档时，可在现有 `gates` 下设置：

```yaml
gates:
  required_docs:
    - spec.md
    - test_plan.md
```

`init` 默认保留已有文件。可用 `--agents ./my-agent.md` 指定模板。**`init --force` 会覆盖 .loop 下的 config.yaml、SPEC.md 和 AGENTS.md**，升级单个配置项时直接编辑对应字段即可。

```bash
looper doctor --json
looper run feat-order --agent codex
looper report --task feat-order
git diff HEAD...loop/feat-order
# 审阅报告和代码后，在目标分支执行
looper cleanup feat-order --merge
```

### 命令速查

| 命令 | 作用与影响 |
| --- | --- |
| `init` | 初始化项目配置、规格和 Agent 指引 |
| `doctor` | 检查 Git、配置、前置文档与测试程序。缺文档或不在 Git 仓库中只告警，仍需查看 JSON 各字段 |
| `audit` | 调用审查 Agent 检查规则冲突，`--prompt-only` 仅生成提示 |
| `start <task>` | 从当前 HEAD 创建任务分支和隔离工作区 |
| `verify --task <task>` | 验证当前阶段一次，可用 `--stage` 指定阶段。更新状态，可能还原受保护文件、提交检查点或回滚 |
| `run <task>` | 创建或复用工作区，自动验证、调用 Agent 修复，或恢复暂停的任务 |
| `run --blueprint <path>` | 解析 `BLUEPRINT.yaml`，基于 Kahn 拓扑排序与写集合不相交约束多 Worktree 并发调度并自动合入 |
| `report --task <task>` | 生成或刷新交付报告 |
| `cleanup <task> --merge` | 检查合入条件，合并到当前分支并清理工作区和任务分支 |
| `mcp` | 启动 stdio 服务，供客户端调用工具 |

**单独执行 verify 时请先确认工作目录。** 若已有对应 worktree，Looper 优先使用它。否则会在项目目录直接验证，在有 HEAD 的 Git 仓库中，检查点可能包含当前工作区的其他修改。需要隔离时先运行 `looper start feat-order`。

`verify` 对 `PASS`、`STAGE_PASSED` 和 `STAGE_ROLLED_BACK` 返回退出码 0。遇到 `RETRY`、停止决策或运行错误时返回 1。使用 `--json` 时从 stdout 读取结果，错误信息写入 stderr。运行时错误省略用法提示。

## 双模式运行（CLI + MCP）

### 模式 A：作为 MCP Server 接入日常对话（推荐）

Codex 多项目配置（~/.codex/config.toml）

```toml
[mcp_servers.looper]
command = "looper"
args = ["mcp"]
```

所有工具和 loop_workflow 都可传 project_dir（项目根目录绝对路径）。例如调用 loop_start 时传入 `{"project_dir":"D:/Projects/hello-web","task_name":"hello-service"}`。在返回的 worktree_path 修改代码，后续调用继续传入原项目目录。省略路径时需客户端支持 Roots 并且只返回一个本地目录，否则请显式指定。旧配置若依赖进程当前目录，请加 `--dir .`。

固定单项目可使用以下配置，服务启动后无法通过参数切换仓库。


```json
{
  "mcpServers": {
    "looper": {
      "command": "/path/to/looper",
      "args": ["mcp", "--dir", "/path/to/target-project"]
    }
  }
}
```

暴露能力：
- **Tools**：`loop_doctor`、`loop_start(task_name)`、`loop_verify(task_name, stage?)`（返回 `VerifyResult` 及 `circuit_status`、`breaker_state`、`current_phase`、`phase_transition`）、`loop_report(task_name)`、`loop_cleanup(task_name, merge, force)`
- **Prompt**：`loop_workflow(agents_file?)`（注入精简会话指令并动态加载用户 `AGENTS.md`）

### 模式 B：终端外循环无人值守

```bash
looper run feat-order --dir /path/to/target-project --agent codex
looper report --dir /path/to/target-project --task feat-order
looper cleanup feat-order --dir /path/to/target-project --merge
```

---

### 超时与恢复

`gates.timeout_sec` 限制每条 lint 或测试命令，默认 120 秒。`agents.timeout_sec` 限制每次外部 Agent 调用（含审查），默认 600 秒。旧配置缺少该项时也使用 600 秒。长任务可单独调大后者。

`run` 中 Agent 超时或执行失败时，Looper 以非零状态退出，保留工作区并记录 `pending_resume`。排除故障后，在原项目目录用相同任务名重新运行：

```bash
looper run feat-order --agent codex
```

Looper 先让 Agent 读取原提示并继续处理现有修改，成功后才进入下一轮验证。**暂停期间请勿用 verify 查看进度**，它会实际执行验证并清除待恢复标记。

旧项目若仍使用旧版 Codex 参数，可将 `agents.commands.codex` 更新为 `["codex", "exec", "--approve-for-me", "--ephemeral", "--skip-git-repo-check", "--color", "never", "-C", "{{WORKDIR}}", "{{PROMPT}}"]`。Looper 会把提示作为 Codex 的位置参数传入，并保持标准输入为空。

### 交付与排错

CLI 和 MCP 新任务默认在项目内的 `.loop/worktrees/<task>` 执行。可以在 `.loop/config.yaml` 设置父目录。

```yaml
sandbox:
  worktree_dir: .loop/worktrees
```

相对路径以项目根目录为基准，也接受绝对路径（如 `D:/Looper/worktrees`）。设置为 `..` 可沿用 `../wt-<task>`。外部目录需要 Agent 有写权限。已有任务按 Git 登记的分支和路径继续使用，修改配置不会搬迁任务。项目内的任务目录通过本地 Git 排除规则忽略。

以下文件均相对于该目录下的 `.loop/state/<task>/`。合并清理会删除任务工作区和运行记录，需要留档时请先复制。

| 现象 | 检查位置与处理 |
| --- | --- |
| 配置路径出现 `.loop/.loop` | 将 `--dir` 指向项目根目录 |
| `required_docs` 缺失 | 核对相对路径、文件名和内容，空白文件也无法通过 |
| `No rule to make target 'test'` | 检查 Makefile 的 `test` 目标或调整实际运行的阶段命令 |
| `RETRY` 或熔断 | 查 `evidence.json` 的 `history`、`breaker_state`、阶段 `last_error_tail` / `rollback_reason` 及 `trajectory.jsonl` |
| Agent 暂停 | 查终端错误、`pending_resume.reason` 与 `prompt_file` 指向的修复指令 |
| `PASS` 后主目录未出现代码 | 在任务工作区查看 `REPORT.md` 和代码差异，确认后执行合并 |
| Git 拒绝覆盖本地文件 | 在主目录运行 `git status` 和 `git diff`，妥善保存同路径改动后重试合入 |

合入要求报告存在，且每个阶段已通过或属于允许失败并已回滚的阶段。请检查报告中的人工决策项。

## 提示词与命令对冲审查（`looper audit`）

在黑盒执行前，汇总目标项目的 `SessionGuidelines`、`AGENTS.md`、`SKILL.md`、`SPEC.md` 与 `.loop/config.yaml`，在**独立空临时目录**中调用指定 Agent CLI 做**只读语义对冲审查**。实际权限取决于 `agents.audit_commands` 和外部工具的配置：

```bash
# 调用默认（或指定）Agent CLI 做只读语义审查，存在 HIGH 冲突返回非 0
looper audit --dir /path/to/your-project --agent codex

# 按需纳入全局用户级 Skills（~/.agents/skills 等）
looper audit --dir /path/to/your-project --include-global-skills

# 仅输出组装好的审查 Prompt（方便调试或直接贴入客户端对话）
looper audit --dir /path/to/your-project --prompt-only
```

---

## 目录结构

```text
.
├── cmd/
│   ├── looper/main.go  # 二进制入口 (go install .../cmd/looper -> looper)
│   └── *.go            # 纯 Cobra 参数解析薄壳 (init/doctor/start/verify/run/report/cleanup/mcp/audit)
├── pkg/
│   ├── config/         # .loop/config.yaml、多语言 stages 预设与共享 SessionGuidelines
│   ├── state/          # 原子状态落盘 (.loop/state/<task>/evidence.json 等)
│   ├── sandbox/        # Git Worktree 沙箱、防篡改回滚、变更文件与历史提交查询
│   ├── gate/           # 多阶段状态机、SHA-256 防篡改、Go AST 反作弊、Doctor 与超时清理
│   ├── loop/           # 外循环无人值守编排引擎与去噪错误指纹熔断器 (breaker.go)
│   ├── dag/            # BLUEPRINT.yaml 解析、Kahn 拓扑排序与写集合不相交并发调度器
│   ├── report/         # 确定性无建议交付报告与失败→成功防坑规则蒸馏 (REPORT.md + JSON)
│   ├── adapter/        # 外部无头 Agent CLI 适配器
│   ├── audit/          # 提示词与命令对冲审查 + 奖励标签 JSONL 轨迹落盘
│   └── mcp/            # stdio MCP Server（熔断状态/阶段交接透出，stderr 日志隔离）
├── examples/           # BLUEPRINT.yaml DAG 并发调度示例
├── docs/               # ARCHITECTURE.md、V2_UPGRADE_SPEC.md、V1_VS_V2_GUIDE.md
├── AGENTS.md           # 本仓库开发与测试规范
└── Makefile            # build / test / test-race / fuzz / vet / cross-build / verify-all
```

---

## License

本项目基于 [MIT License](LICENSE) 开源。
