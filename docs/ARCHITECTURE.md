# looper 架构文档 (Architecture)

> 本文档基于 `master` 分支源码整理，描述 `looper` 的总体分层、模块职责、核心执行闭环与运行期数据布局。

---

## 1. 设计原则与双层约束模型

`looper` 是面向多语言项目的 **CLI + MCP 双模式闭环执行引擎**，核心目标是在 AI 编码阶段防止偷改测试、上下文腐烂、提示词对冲、死循环打补丁与主工作区污染。

架构遵循三条核心边界：

1. **硬约束下沉到代码层**：前置文档准入校验（`required_docs`）、防作弊文件回滚、多阶段门禁验证与防空跑检测、3 信号循环打补丁检测、阶段入口回滚、Worktree 隔离、只读 `audit` 命令表与合入终审卡口（`cleanup --merge`）全部由 Go 代码强制执行，不依赖大模型自觉遵守。若涉及既有需求/契约演进（需调整基线测试断言），应在基线分支人工更新并提交后再启动新任务，不在任务内放开受保护测试白名单。
2. **软约束通过会话指令注入**：零打断、沿用代码风格、最小改动、专注当前任务等行为规范通过共享常量 `config.SessionGuidelines` 与用户自定义 `AGENTS.md` 注入会话。
3. **目标目录隔离**：所有子命令支持 `-C` / `--dir <target>`，严格作用于目标项目仓库，不与 `looper` 自身仓库耦合。

---

## 2. 总体分层架构

```mermaid
flowchart TD
    User["开发者 / IDE Agent / CI"] --> CLI["CLI 入口层<br/>cmd/looper/main.go + cmd/*.go"]
    User --> MCP["MCP Server 层<br/>pkg/mcp/server.go (stdio)"]

    CLI --> Config["pkg/config<br/>配置、语言预设、会话指令"]
    CLI --> Audit["pkg/audit<br/>只读语义对冲审查"]
    CLI --> DAG["pkg/dag<br/>统一 Blueprint 执行引擎<br/>（含单任务隐式转换）"]
    CLI --> Gate["pkg/gate<br/>多阶段门禁、诊断、进程树控制"]
    CLI --> Sandbox["pkg/sandbox<br/>Worktree 隔离、集成分支、防作弊、历史溯源"]

    MCP --> Gate
    MCP --> Sandbox
    MCP --> Config

    DAG --> Sandbox
    DAG --> Gate
    DAG --> Adapter["pkg/adapter<br/>无头 Agent CLI 适配器"]
    DAG --> State["pkg/state<br/>evidence.json / run.json 持久化"]

    Audit --> Config
    Audit --> Adapter

    Gate --> State
    Gate --> Sandbox
    Gate --> Report["pkg/report<br/>确定性无建议交付报告"]
    Report --> State
    Report --> Sandbox
    Report --> Config
```

---

## 3. 目录结构与模块职责

### 3.1 入口与命令层（`cmd/`）

`cmd/` 仅作为 Cobra 参数解析与终端/JSON 输出薄壳，核心逻辑全部收敛在 `pkg/`：

| 文件 | 命令 | 职责 |
| :--- | :--- | :--- |
| `cmd/looper/main.go` | `looper` | 二进制入口，确保 `go install .../cmd/looper@latest` 产出 `looper` |
| `cmd/root.go` | 全局根命令 | 注册目录参数和公共 JSON 输出。Cobra 统一报告错误，参数解析及位置参数校验通过后由 `PersistentPreRun` 关闭运行错误的 Usage 输出 |
| `cmd/init.go` | `looper init` | 多语言探测并初始化 `.loop/config.yaml`、`SPEC.md`、`AGENTS.md` |
| `cmd/doctor.go` | `looper doctor` | 检查 Git、仓库状态、配置合法性及测试命令可执行性 |
| `cmd/audit.go` | `looper audit` | 汇总提示词与配置资产，调用只读 Agent CLI 审查规则对冲 |
| `cmd/start.go` | `looper start` | 在 `.loop/worktrees/<task>` 创建隔离 Worktree 与 `loop/<task>` 分支 |
| `cmd/verify.go` | `looper verify` | 推进多阶段验证门禁并输出结构化 `VerifyResult` |
| `cmd/report.go` | `looper report` | 按需生成确定性无建议交付报告 `REPORT.md` |
| `cmd/run.go` | `looper run` | 将单任务转为隐式单节点 Blueprint 执行，或作为 `--blueprint` 兼容别名委托给 `blueprint run` |
| `cmd/blueprint.go` | `looper blueprint` | Blueprint 全生命周期命令组（`init` / `validate` / `plan` / `run` / `status` / `resume` / `cleanup`） |
| `cmd/cleanup.go` | `looper cleanup` | 可选合并 `loop/<task>` 并清理 Worktree 与分支 |
| `cmd/mcp.go` | `looper mcp` | 启动 stdio MCP Server |

---

### 3.2 核心引擎包（`pkg/`）

#### 1. `pkg/config` — 配置、语言预设与会话规范
- **文件**：`pkg/config/config.go`
- **核心职责**：
  - 定义 `.loop/config.yaml` 结构（`GatesConfig`、`StageConfig`、`CircuitBreakerConfig`、`AgentsConfig`）。
  - 内置 `go`、`node`、`python`、`rust`、`generic` 多语言预设。前四种预设配置四阶段，`generic` 使用 `test_cmd: make test` 回退到单阶段 `unit`，支持 `DetectLanguage` 自动探测。
  - 提供 `InitWithOptions` 幂等初始化（`--force` 统一覆写 3 个文件）。
  - 维护 `SessionGuidelines` 与 `BuildSessionInstructions`，自动发现并拼装目标仓库的 `AGENTS.md` / `.loop/AGENTS.md` / `agent.md`。
  - 显式分离两套外部 Agent CLI 命令表：`agents.commands`（可写外循环）与 `agents.audit_commands`（只读审查，默认内置 `claude`、`gemini`、`codex`）。

#### 2. `pkg/state` — 跨轮次状态持久化
- **文件**：`pkg/state/store.go`
- **核心职责**：
  - 读写 `.loop/state/<task>/evidence.json`，持久化任务基线 `BaseCommit`、已验证提交 `VerifiedCommit`、当前阶段索引 `CurrentStageIndex`、各阶段状态 `StageState`（`EntryCommit`、`Round`、`BestFailureCount`、`ErrorHashes`、`AllTouchedFiles`、`RollbackReason`、`LastErrorTail`）及完整轮次记录 `History`。
  - 统一管理 `.loop/state/<task>/` 下 `evidence.json`、`prompt_<round>.md`、`REPORT.md` 和 `trajectory.jsonl` 路径。
  - `Evidence.PendingResume`（JSON 键 `pending_resume`）保存中断调用的 `agent`、`stage`、`round`、`prompt_file` 和 `reason`。`current_round` 是全任务累计验证轮数，`stages` 独立记录每阶段轮数。
  - 提供跨包共享的 `TailLines` 日志尾行截取工具。

#### 3. `pkg/sandbox` — Git Worktree 隔离与防作弊
- **文件**：`pkg/sandbox/git.go`
- **核心职责**：
  - `GitManager` 封装全部 Git 操作：
    - `Create` / `Cleanup`：创建与清理 `.loop/worktrees/<task>`（`loop/<task>` 分支），自动同步 `.loop/`（排除 `state/`、`worktrees/` 和嵌套 Git 仓库）并打初始快照。
    - `GuardProtected`：扫描未暂存与已暂存（`--cached`）差异，命中 `protected_regex` 的文件立即取消暂存并还原 `HEAD`（新建暂存文件则删除），返回 `violated_files`。
    - `Checkpoint` / `RollbackToCommit`：阶段通过时提交检查点（排除 `.loop/state`）；触发回滚时硬重置到阶段入口 `EntryCommit` 并清理未跟踪文件（保留 `.loop/state`）。
    - `ChangedFiles` / `FileHistory`：统计本阶段改动文件，并通过 `git cat-file` + `git log` 判断问题文件是否属于任务基线前已存在的历史代码。

#### 4. `pkg/gate` — 多阶段门禁、循环打补丁检测与环境诊断
- **文件**：
  - `pkg/gate/runner.go`：核心门禁执行引擎 `GateRunner`
  - `pkg/gate/service.go`：工作区解析（兼容无 `HEAD` 仓库）、`VerifyTask`、`GenerateTaskReport`
  - `pkg/gate/doctor.go`：环境与配置诊断 `RunDoctor` / `DoctorReport`
  - `pkg/gate/proc_unix.go` / `pkg/gate/proc_windows.go`：跨平台进程组超时与整棵进程树终止
- **核心职责**：
  - 按序推进 `gates.stages`（未配置时回退单阶段 `test_cmd`），入口强校验 `gates.required_docs` 存在且非空，并将 `required_docs` 自动并入 `EffectiveProtectedRegex()` 防篡改保护。
  - 首阶段先跑 `lint_cmd`，跨平台带超时运行阶段命令；默认启用防空跑检测（`isEmptyTestRun`），拦截 `[no test files]` / `collected 0 items` / `running 0 tests` 等假绿输出（可按阶段配 `allow_empty: true` 豁免）。
  - 提供 `StartTask`（`start` / `run` / MCP `loop_start` 准入校验、Worktree 创建与自定义 `required_docs` 同步）与 `CleanupTask` / `CheckMergeReady`（`cleanup --merge` 合入终审：校验所有阶段已完成且 `REPORT.md` 已生成）。
  - `pkg/gate/breaker.go` 根据错误指纹和篡改次数计算熔断状态。`VerifyStage` 统一形成最终决策，写入各轮证据与轨迹。CLI、DAG 和 MCP 共用这份结果。
  - 同一阶段连续三次相同错误指纹或连续两次篡改时停止，优先于 `continue_on_fail`。普通任务还可启用阶段内的错误重复与失败数回升检测，DAG 不启用这两项。
  - 阶段回滚规则或轮数上限生效时，任务工作树回到 `EntryCommit`。按顺序运行的非阻断阶段有下一阶段时可继续。

#### 5. `pkg/report` — 确定性无建议交付报告
- **文件**：`pkg/report/report.go`
- **核心职责**：
  - **零 LLM 参与**：完全由 `evidence.json`、`.loop/SPEC.md` 与 Git 历史确定性生成 `.loop/state/<task>/REPORT.md`。
  - 输出总体完成率、各阶段执行状态表，以及需要人工决策的回滚项（对应功能与失败用例、回滚原因、是否涉及历史代码及最近历史提交、错误尾行摘要）。
  - 模板从结构上不输出修复建议，将关键架构/业务取舍交由人工决策。

#### 6. `pkg/adapter` — 外部无头 Agent CLI 适配器
- **文件**：`pkg/adapter/adapter.go`
- **核心职责**：
  - 模板包含 `{{PROMPT}}` 时展开提示正文，`{{PROMPT_FILE}}` 展开提示文件绝对路径，`{{WORKDIR}}` 展开工作目录。没有提示词或提示文件占位符时通过 stdin 传入正文。默认可写 Codex 命令为 `codex exec --approve-for-me --ephemeral --skip-git-repo-check --color never -C <workdir> <prompt>`，Codex 调用保持 stdin 为空。
  - 修复与审查共用 `agents.timeout_sec`（每次调用默认 600 秒），各条门禁命令使用 `gates.timeout_sec`（默认 120 秒）。
  - 提供 `Execute`（读取 `agents.commands`）与 `ExecuteAudit`（读取 `agents.audit_commands`）两个显式入口，缺失配置时精确提示对应配置键。

#### 7. `pkg/dag` — 统一 Blueprint 执行引擎（取代原 `pkg/loop`）
- **文件**：`pkg/dag/blueprint.go`、`pkg/dag/templates.go`、`pkg/dag/state.go`、`pkg/dag/executor.go`、`pkg/dag/scheduler.go`
- **核心职责**：
  - 统一承载单任务隐式蓝图（`FromTaskConfig`：`merge_policy=manual`、`verify_first=true`、原始任务名）与多节点并发蓝图。
  - 支持节点内 `stages` 与单命令 `gate_cmd`、`merge_policy`（`auto` 兼容直接合入 / `manual` 经 `loop/<name>` 集成分支人工合入）、蓝图级可选 `required_docs` / `lint_cmd`、节点级 `stop_on_same_error` / `rollback_on_regression` 开关。
  - 通用化 `pending_resume` 中断续跑与 `AGENTS.md` / `SessionGuidelines` 注入，提供 `Plan` 并发波次预览与内置模板（`single-stage` / `multi-stage` / `parallel-modules` / `refactor-fuzz`）。
  - 蓝图运行态原子持久化于 `.loop/state/blueprints/<name>/run.json`（支持自定义 `--state-dir`）。

#### 8. `pkg/audit` — 只读语义对冲审查
- **文件**：
  - `pkg/audit/collect.go`：目录校验、资产汇总（`SessionGuidelines`、`AGENTS.md`、`SPEC.md`、`config.yaml`、项目/全局 `SKILL.md`）、大小写感知去重与宿主机外部路径脱敏（`~/...` / `<external>/...`）
  - `pkg/audit/audit.go`：拼装只读审查提示词，创建严格空临时目录与外部临时提示词文件，通过 `adapter.ExecuteAudit` 调用只读 Agent CLI 并强制执行 `HasHighRisk`
  - `pkg/audit/parse.go` 只从 Agent 标准输出解析包含 `has_high_risk` 和 `findings` 的完整结果。

#### 9. `pkg/mcp` — stdio MCP Server
- **文件**：`pkg/mcp/server.go`
- **核心职责**：
  - 基于 `github.com/mark3labs/mcp-go` 暴露 5 个工具：`loop_doctor`、`loop_verify`、`loop_report`、`loop_start`、`loop_cleanup`。
  - 工具与 Prompt 共用项目解析入口。启动参数 `--dir` 固定项目，否则按请求读取 `project_dir` 或查询唯一的本地 MCP Root。无共享当前目录，多个 Roots 时要求显式传参。
  - 注册 `loop_workflow` 会话 Prompt，动态注入 `SessionGuidelines`、用户 `AGENTS.md` 及多阶段决策指令（`RETRY` / `STAGE_PASSED` / `STAGE_ROLLED_BACK` / `PASS` / `STOP_*`）。

---

## 4. 核心执行流

### 4.1 多阶段验证与回滚流（`looper verify` / `loop_verify`）

```mermaid
flowchart LR
    Start["looper verify"] --> Guard["GuardProtected<br/>还原违规测试/SPEC修改"]
    Guard --> Docs{"前置文档存在且非空？"}
    Docs -->|否| Abort["返回错误，不增加轮次"]
    Docs -->|是| Run["执行当前阶段<br/>(首阶段含 lint_cmd)"]
    Run --> PassCheck{"通过?"}
    PassCheck -- "是" --> Ckpt["Git Checkpoint<br/>(排除 .loop/state)"]
    Ckpt --> More{"还有未完成阶段?"}
    More -- "是" --> SP["STAGE_PASSED<br/>推进下一阶段"]
    More -- "否" --> AllPass["PASS<br/>生成 REPORT.md"]

    PassCheck -- "否" --> LoopCheck{"命中循环打补丁<br/>或 max_rounds?"}
    LoopCheck -- "否" --> Retry["RETRY<br/>继续修复当前阶段"]
    LoopCheck -- "是" --> RB["RollbackToCommit<br/>回滚至 EntryCommit"]
    RB --> Cont{"continue_on_fail<br/>按序运行且有下一阶段?"}
    Cont -- "是" --> SRB["STAGE_ROLLED_BACK<br/>记录并推进下一阶段"]
    Cont -- "否" --> Stop["STOP_CIRCUIT_BREAKER /<br/>STOP_MAX_ROUNDS<br/>生成 REPORT.md"]
```

### 4.2 外循环与中断恢复（`looper run`）

```mermaid
flowchart TD
    Start["加载主目录配置并校验文档"] --> WT["创建或复用任务 worktree"]
    WT --> Pending{"存在 pending_resume？"}
    Pending -->|是| Resume["读取原提示，添加恢复说明"]
    Pending -->|否| Verify["验证当前阶段并记录轮次"]
    Resume --> Agent["调用外部 Agent"]
    Verify --> Decision{"验证决策"}
    Decision -->|RETRY| Prompt["写入本轮提示文件"]
    Prompt --> Agent
    Agent --> Success{"Agent 执行成功？"}
    Success -->|否| Pause["保存 pending_resume，保留工作区并退出"]
    Pause -.同名任务重新运行.-> Start
    Success -->|是| Clear["清除已有的恢复标记"]
    Clear --> Verify
    Decision -->|STAGE_PASSED 或 STAGE_ROLLED_BACK| Verify
    Decision -->|PASS| Ready["生成报告，等待人工合入"]
    Decision -->|STOP_*| Stop["生成报告，停止任务"]
```

恢复时优先采用显式 `--agent`，其次使用中断记录中的 Agent，最后回退到配置默认值。恢复依赖原工作区与提示文件，缺失提示会直接报错。Agent 再次失败时更新中断原因，期间不增加验证轮次。

`verify` 和 MCP 的 `loop_verify` 直接调用门禁引擎。完成一轮验证并写入证据时会清除 `pending_resume`。查看进度应读取证据文件，恢复任务应执行同名 `run`。

### 4.3 只读提示词对冲审查流（`looper audit`）

1. `collect.go` 校验目标目录存在，收集 `<looper:session-guidelines>`、各类 `AGENTS.md`、`.loop/SPEC.md`、`.loop/config.yaml`、项目级 `SKILL.md`（以及可选 `--include-global-skills` / `--skills` / `--agents`），去重并对仓库外路径脱敏。
2. `audit.go` 将审查提示词写入空工作目录**之外**的临时文件，并在严格空的临时目录中通过 `adapter.ExecuteAudit` 执行 `agents.audit_commands` 中配置的只读 CLI。
3. `parse.go` 优先从 Markdown 代码块、回退从右向左扫描提取合法裁决 JSON；只要存在 `HIGH` 级发现即强制 `HasHighRisk = true` 并以非 0 退出码阻断。

---

## 5. 目标仓库运行期数据布局

以下为执行 `looper run feat-order` 后的目录示例。主目录提供配置，任务工作区保存分支代码及运行记录。

```text
target-repo/
└── .loop/
    ├── config.yaml
    ├── SPEC.md
    ├── AGENTS.md
    ├── DESIGN.md                    # 默认要求，用户准备
    ├── TEST_PLAN.md                 # 默认要求，用户准备
    └── worktrees/
        └── feat-order/              # 分支 loop/feat-order
            └── .loop/state/feat-order/
                ├── evidence.json    # 阶段、历史与可选的 pending_resume
                ├── prompt_1.md      # 普通任务按全局验证轮次命名，DAG 按节点尝试次数命名
                └── REPORT.md        # 终态生成或手动运行 report
```

- CLI 和 MCP 共享 `sandbox.worktree_dir`。相对路径从项目根目录解析，支持绝对路径，设为 `..` 时使用旧布局 `../wt-<task>`。项目内任务目录通过 Git 的 `info/exclude` 忽略。
- 恢复、验证、报告与清理按当前仓库的 `git worktree list --porcelain -z` 查找 `loop/<task>`，校验路径和 Git 公共目录，兼容旧任务及配置变更。
- `StartTask` 从 HEAD 创建任务分支，复制主目录的 `.loop/`（排除状态与工作树目录），并同步自定义相对路径前置文档。快照可能包含主目录尚未提交的配置改动。
- `verify` 和 `report` 在有 HEAD 的 Git 仓库中优先使用同名任务工作区，否则使用项目目录。在项目目录验证时，Looper 只记录检查结果，不自动执行 Git 还原、提交或回滚。
- `CheckMergeReady` 要求每个配置阶段为 `passed`，或同时满足 `continue_on_fail: true` 和 `rolled_back`，并要求报告文件存在、任务 HEAD 匹配已验证提交。
- `GitManager.Cleanup` 在合并或移除工作树之前调用 `state.Archive`，将任务已有的运行文件复制到主仓库 `.loop/state/<task>/runs/` 下的临时目录，然后重命名为独立的历史目录。归档失败时保留工作树。清理结束后用 `cleanup.json` 记录是否请求合入、合入是否成功和清理是否完成。
- `cleanup --merge` 拒绝未提交改动，按验证过的提交 SHA 执行 `git merge --no-ff`。合并成功后移除工作树并清理任务分支，不提前删除活动证据。
- DAG 在 Agent 失败、门禁结束或上下文取消后先记录节点结果，再生成报告并清理。失败路径独立于已取消的上下文。历史与活动证据分开存放，只有 `report` 在没有活动工作树和本地活动证据时读取最近一次归档。历史报告无需当前项目配置，不能用于授权新的合入。
- CLI 使用 `internal/runlog` 将命令级日志注入上下文，Agent 调用和门禁评估每 30 秒记录一次耗时，结束时停止计时。日志只写到标准错误，MCP 的标准输入输出不受影响。
