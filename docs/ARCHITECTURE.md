# looper 架构文档 (Architecture)

> 本文档基于 `master` 分支源码整理，描述 `looper` 的总体分层、模块职责、核心执行闭环与运行期数据布局。

---

## 1. 设计原则与双层约束模型

`looper` 是面向多语言项目的 **CLI + MCP 双模式闭环执行引擎**，核心目标是在 AI 编码阶段防止偷改测试、上下文腐烂、提示词对冲、死循环打补丁与主工作区污染。

架构遵循两条核心边界：

1. **硬约束下沉到代码层**：前置文档准入校验（`required_docs`）、防作弊文件回滚、多阶段门禁验证与防空跑检测、3 信号循环打补丁检测、阶段入口回滚、Worktree 隔离、只读 `audit` 命令表与合入终审卡口（`cleanup --merge`）全部由 Go 代码强制执行，不依赖大模型自觉遵守。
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
    CLI --> Loop["pkg/loop<br/>无人值守外循环编排"]
    CLI --> Gate["pkg/gate<br/>多阶段门禁、诊断、进程树控制"]
    CLI --> Sandbox["pkg/sandbox<br/>Worktree 隔离、防作弊、历史溯源"]

    MCP --> Gate
    MCP --> Sandbox
    MCP --> Config

    Loop --> Sandbox
    Loop --> Gate
    Loop --> Adapter["pkg/adapter<br/>无头 Agent CLI 适配器"]
    Loop --> State["pkg/state<br/>evidence.json 持久化"]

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
| `cmd/root.go` | 全局根命令 | 注册 `-C` / `--dir <target>` 工作目录参数与公共 JSON 输出工具 |
| `cmd/init.go` | `looper init` | 多语言探测并初始化 `.loop/config.yaml`、`SPEC.md`、`AGENTS.md` |
| `cmd/doctor.go` | `looper doctor` | 检查 Git、仓库状态、配置合法性及测试命令可执行性 |
| `cmd/audit.go` | `looper audit` | 汇总提示词与配置资产，调用只读 Agent CLI 审查规则对冲 |
| `cmd/start.go` | `looper start` | 在 `../wt-<task>` 创建隔离 Worktree 与 `loop/<task>` 分支 |
| `cmd/verify.go` | `looper verify` | 推进多阶段验证门禁并输出结构化 `VerifyResult` |
| `cmd/report.go` | `looper report` | 按需生成确定性无建议交付报告 `REPORT.md` |
| `cmd/run.go` | `looper run` | 无人值守外循环编排（Worktree + 门禁 + 外部 Agent CLI） |
| `cmd/cleanup.go` | `looper cleanup` | 可选合并 `loop/<task>` 并清理 Worktree 与分支 |
| `cmd/mcp.go` | `looper mcp` | 启动 stdio MCP Server |

---

### 3.2 核心引擎包（`pkg/`）

#### 1. `pkg/config` — 配置、语言预设与会话规范
- **文件**：`pkg/config/config.go`
- **核心职责**：
  - 定义 `.loop/config.yaml` 结构（`GatesConfig`、`StageConfig`、`CircuitBreakerConfig`、`AgentsConfig`）。
  - 内置 `go`、`node`、`python`、`rust`、`generic` 多语言预设（含默认 4 阶段 `unit` / `mock` / `smoke` / `e2e` 与 `protected_regex`），支持 `DetectLanguage` 自动探测。
  - 提供 `InitWithOptions` 幂等初始化（`--force` 统一覆写 3 个文件）。
  - 维护 `SessionGuidelines` 与 `BuildSessionInstructions`，自动发现并拼装目标仓库的 `AGENTS.md` / `.loop/AGENTS.md` / `agent.md`。
  - 显式分离两套外部 Agent CLI 命令表：`agents.commands`（可写外循环）与 `agents.audit_commands`（只读审查，默认内置 `claude`、`gemini`、`codex`）。

#### 2. `pkg/state` — 跨轮次状态持久化
- **文件**：`pkg/state/store.go`
- **核心职责**：
  - 读写 `.loop/state/<task>/evidence.json`，持久化任务基线 `BaseCommit`、当前阶段索引 `CurrentStageIndex`、各阶段状态 `StageState`（`EntryCommit`、`Round`、`BestFailureCount`、`ErrorHashes`、`LastTouchedFiles`、`AllTouchedFiles`、`RollbackReason`、`LastErrorTail`）及完整轮次记录 `History`。
  - 统一管理 `.loop/state/<task>/` 下 `evidence.json`、`prompt_<round>.md`、`REPORT.md` 路径。
  - 提供跨包共享的 `TailLines` 日志尾行截取工具。

#### 3. `pkg/sandbox` — Git Worktree 隔离与防作弊
- **文件**：`pkg/sandbox/git.go`
- **核心职责**：
  - `GitManager` 封装全部 Git 操作：
    - `Create` / `Cleanup`：创建与清理 `../wt-<task>`（`loop/<task>` 分支），自动同步 `.loop/`（排除 `state/`）并打初始快照。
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
  - **3 信号循环打补丁检测（`detectPatchLoop`）**：
    1. `PATCH_LOOP_OSCILLATION`：错误尾行归一化哈希在当前阶段历史中重复出现；
    2. `PATCH_LOOP_REGRESSION`：失败用例数较阶段历史最优值增加；
    3. `PATCH_LOOP_SAME_FILES`：连续两轮改动完全相同的文件集合且失败数未下降。
  - 命中任一信号或达到 `max_rounds` 时，回滚当前阶段至 `EntryCommit`：
    - 非阻断阶段（`continue_on_fail: true`）返回 `STAGE_ROLLED_BACK` 并推进到下一阶段；
    - 阻断阶段返回 `STOP_CIRCUIT_BREAKER` / `STOP_MAX_ROUNDS` 并触发终态交付报告生成。

#### 5. `pkg/report` — 确定性无建议交付报告
- **文件**：`pkg/report/report.go`
- **核心职责**：
  - **零 LLM 参与**：完全由 `evidence.json`、`.loop/SPEC.md` 与 Git 历史确定性生成 `.loop/state/<task>/REPORT.md`。
  - 输出总体完成率、各阶段执行状态表，以及需要人工决策的回滚项（对应功能与失败用例、回滚原因、是否涉及历史代码及最近历史提交、错误尾行摘要）。
  - 模板从结构上不输出修复建议，将关键架构/业务取舍交由人工决策。

#### 6. `pkg/adapter` — 外部无头 Agent CLI 适配器
- **文件**：`pkg/adapter/adapter.go`
- **核心职责**：
  - 展开 `{{PROMPT}}` 与 `{{PROMPT_FILE}}` 占位符，带超时在指定 `workDir` 中调用外部 Agent CLI。
  - 提供 `Execute`（读取 `agents.commands`）与 `ExecuteAudit`（读取 `agents.audit_commands`）两个显式入口，缺失配置时精确提示对应配置键。

#### 7. `pkg/loop` — 无人值守外循环引擎
- **文件**：`pkg/loop/engine.go`
- **核心职责**：
  - 串联 `sandbox.Create` → `gate.Verify` → 生成本轮独立提示词 `prompt_<round>.md`（注入 `SessionGuidelines`、用户 `AGENTS.md`、错误尾行与受保护告警）→ `adapter.Execute`（使用独立超时 `agents.timeout_sec`）→ 直到 `PASS` 或 `STOP_*` 退出。
  - 当 Agent 超时或执行出错时，立即暂停外循环、保留 worktree 现场并在 `evidence.json` 记录 `pending_resume`；再次执行 `looper run <task>` 时跳过前置 `Verify`，直接续跑未完成轮次，避免误算失败轮次或误触发熔断回滚。
  - 全程使用 `github.com/go-kit/log` 输出结构化日志。

#### 8. `pkg/audit` — 只读语义对冲审查
- **文件**：
  - `pkg/audit/collect.go`：目录校验、资产汇总（`SessionGuidelines`、`AGENTS.md`、`SPEC.md`、`config.yaml`、项目/全局 `SKILL.md`）、大小写感知去重与宿主机外部路径脱敏（`~/...` / `<external>/...`）
  - `pkg/audit/audit.go`：拼装只读审查提示词，创建严格空临时目录与外部临时提示词文件，通过 `adapter.ExecuteAudit` 调用只读 Agent CLI 并强制执行 `HasHighRisk`
  - `pkg/audit/parse.go`：从含日志噪声或 Markdown 围栏的 Agent 输出中提取结构化 JSON 裁决

#### 9. `pkg/mcp` — stdio MCP Server
- **文件**：`pkg/mcp/server.go`
- **核心职责**：
  - 基于 `github.com/mark3labs/mcp-go` 暴露 5 个工具：`loop_doctor`、`loop_verify`、`loop_report`、`loop_start`、`loop_cleanup`。
  - 注册 `loop_workflow` 会话 Prompt，动态注入 `SessionGuidelines`、用户 `AGENTS.md` 及多阶段决策指令（`RETRY` / `STAGE_PASSED` / `STAGE_ROLLED_BACK` / `PASS` / `STOP_*`）。

---

## 4. 核心执行流

### 4.1 多阶段验证与回滚流（`looper verify` / `loop_verify`）

```mermaid
flowchart LR
    Start["looper verify"] --> Guard["GuardProtected<br/>还原违规测试/SPEC修改"]
    Guard --> Run["执行当前阶段<br/>(首阶段含 lint_cmd)"]
    Run --> PassCheck{"通过?"}
    PassCheck -- "是" --> Ckpt["Git Checkpoint<br/>(排除 .loop/state)"]
    Ckpt --> More{"还有未完成阶段?"}
    More -- "是" --> SP["STAGE_PASSED<br/>推进下一阶段"]
    More -- "否" --> AllPass["PASS<br/>生成 REPORT.md"]

    PassCheck -- "否" --> LoopCheck{"命中循环打补丁<br/>或 max_rounds?"}
    LoopCheck -- "否" --> Retry["RETRY<br/>继续修复当前阶段"]
    LoopCheck -- "是" --> RB["RollbackToCommit<br/>回滚至 EntryCommit"]
    RB --> Cont{"continue_on_fail<br/>且有下一阶段?"}
    Cont -- "是" --> SRB["STAGE_ROLLED_BACK<br/>记录并推进下一阶段"]
    Cont -- "否" --> Stop["STOP_CIRCUIT_BREAKER /<br/>STOP_MAX_ROUNDS<br/>生成 REPORT.md"]
```

### 4.2 只读提示词对冲审查流（`looper audit`）

1. `collect.go` 校验目标目录存在，收集 `<looper:session-guidelines>`、各类 `AGENTS.md`、`.loop/SPEC.md`、`.loop/config.yaml`、项目级 `SKILL.md`（以及可选 `--include-global-skills` / `--skills` / `--agents`），去重并对仓库外路径脱敏。
2. `audit.go` 将审查提示词写入空工作目录**之外**的临时文件，并在严格空的临时目录中通过 `adapter.ExecuteAudit` 执行 `agents.audit_commands` 中配置的只读 CLI。
3. `parse.go` 优先从 Markdown 代码块、回退从右向左扫描提取合法裁决 JSON；只要存在 `HIGH` 级发现即强制 `HasHighRisk = true` 并以非 0 退出码阻断。

---

## 5. 目标仓库运行期数据布局

`looper` 不在自身仓库产生中间状态，所有配置与运行产物均落在目标项目的 `.loop/` 目录中：

```text
<target-repo>/
└── .loop/
    ├── config.yaml                 # 阶段门禁、受保护正则、熔断阈值、commands / audit_commands
    ├── SPEC.md                     # 任务规格书（受防作弊保护）
    ├── AGENTS.md                   # 项目级 Agent 规范
    └── state/<task>/               # 运行期中间产物（Checkpoint 与回滚自动排除）
        ├── evidence.json           # 多阶段/跨轮次确定性状态与历史证据
        ├── prompt_<round>.md       # 外循环每轮生成的独立上下文提示词
        └── REPORT.md               # 确定性无建议交付与人工决策报告
```
