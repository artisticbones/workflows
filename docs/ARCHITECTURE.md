# looper 架构文档 (Architecture)

> 本文档基于当前仓库源码整理，描述 `looper` 的统一 Blueprint 架构、分层职责、核心执行流与运行期数据布局。

---

## 1. 设计原则与双层约束模型

`looper` 是面向多语言项目的 **CLI + MCP 双模式闭环执行引擎**，在 AI 编码阶段防止偷改测试、上下文腐烂、提示词对冲、死循环打补丁与主工作区污染。

1. **硬约束下沉到代码层**：前置文档准入校验（`required_docs`）、SHA-256 防篡改与还原、Go AST 导出签名锁与反作弊、多阶段门禁与防空跑检测、去噪错误指纹熔断、阶段入口回滚、Worktree 隔离、写集合越界检查、只读 `audit` 命令表、Agent CLI 预检与合入终审卡口全部由 Go 代码强制执行。
2. **软约束通过会话指令注入**：零打断、沿用代码风格、最小改动、专注当前任务等规范通过 `config.SessionGuidelines` 与目标仓库 `AGENTS.md` 注入会话。
3. **目标目录隔离**：所有 CLI 子命令支持 `-C` / `--dir <target>`，严格作用于目标仓库；MCP 支持按请求传 `project_dir` 或从唯一本地 Root 解析。

---

## 2. 总体分层架构

```mermaid
flowchart TD
    User["开发者 / IDE Agent / CI"] --> CLI["CLI 入口层<br/>cmd/looper/main.go + cmd/*.go"]
    User --> MCP["MCP Server 层<br/>pkg/mcp (stdio)"]

    CLI --> Config["pkg/config<br/>配置、语言预设、会话指令"]
    CLI --> Audit["pkg/audit<br/>只读语义对冲审查"]
    CLI --> DAG["pkg/dag<br/>统一 Blueprint 执行引擎<br/>（含单任务隐式转换）"]
    CLI --> Gate["pkg/gate<br/>门禁、防篡改、AST、熔断、Doctor"]
    CLI --> Sandbox["pkg/sandbox<br/>Worktree、集成分支、还原、补丁备份"]

    MCP --> Gate
    MCP --> Sandbox
    MCP --> Config

    DAG --> Sandbox
    DAG --> Gate
    DAG --> Adapter["pkg/adapter<br/>无头 Agent CLI 适配器"]
    DAG --> State["pkg/state<br/>evidence.json / trajectory / 归档"]

    Audit --> Config
    Audit --> Adapter

    Gate --> State
    Gate --> Sandbox
    Gate --> Report["pkg/report<br/>确定性无建议交付报告与蒸馏"]
    Gate --> ExecUtil["internal/executil<br/>跨平台进程树终止"]
    CLI --> RunLog["internal/runlog<br/>stderr logfmt 进度日志"]
    Report --> State
    Report --> Sandbox
    Report --> Config
```

---

## 3. 目录结构与模块职责

### 3.1 入口与命令层（`cmd/`）

`cmd/` 仅作为 Cobra 参数解析与终端/JSON 输出薄壳：

| 文件 | 命令 | 职责 |
| :--- | :--- | :--- |
| `cmd/looper/main.go` | `looper` | 二进制入口，保证 `go install .../cmd/looper@latest` 产出 `looper` |
| `cmd/root.go` | 全局根命令 | 注册 `-C`/`--dir` 与 `printJSON`；参数校验通过后关闭运行时错误的 Usage 输出，挂载 `runlog` |
| `cmd/init.go` | `looper init` | 多语言探测并幂等初始化 `.loop/config.yaml`、`SPEC.md`、`AGENTS.md` |
| `cmd/doctor.go` | `looper doctor` | 检查 Git、仓库状态、配置合法性、前置文档与测试命令可执行性 |
| `cmd/audit.go` | `looper audit` | 汇总提示词与配置资产，调用只读 Agent CLI 审查规则对冲 |
| `cmd/start.go` | `looper start` | 在配置的 `worktree_dir` 创建隔离工作树与 `loop/<task>` 分支 |
| `cmd/verify.go` | `looper verify` | 执行单阶段门禁验证并输出结构化 `VerifyResult` |
| `cmd/report.go` | `looper report` | 生成或读取归档的确定性无建议交付报告 `REPORT.md` |
| `cmd/run.go` | `looper run` | 单任务隐式转换为单节点 Blueprint 执行；`--blueprint` 委托给 `blueprint run`（保留 `--fail-fast` 与 `preflightAgentCLI`） |
| `cmd/blueprint.go` | `looper blueprint` | Blueprint 全生命周期命令组（`init` / `validate` / `plan` / `run` / `status` / `resume` / `cleanup`） |
| `cmd/cleanup.go` | `looper cleanup` | 执行合入终审卡口并可选合并 `loop/<task>`、归档并清理工作树与分支 |
| `cmd/mcp.go` | `looper mcp` | 启动 stdio MCP Server（可选 `--dir` 固定单项目） |

### 3.2 内部支撑包（`internal/`）

- `internal/executil/proc_unix.go` / `proc_windows.go`：跨平台进程组创建与超时整棵进程树终止。
- `internal/runlog/log.go`：向 `stderr` 写入带 UTC 时间戳的 logfmt 进度日志与定时心跳探针，避免污染 `stdout` / MCP JSON-RPC。

### 3.3 核心引擎包（`pkg/`）

#### 1. `pkg/config` — 配置、语言预设与会话规范
- `pkg/config/config.go`：定义 `.loop/config.yaml`（`SandboxConfig`、`GatesConfig`、`StageConfig`、`CircuitBreakerConfig`、`AgentsConfig`、`PostRunConfig`）；内置 `go`/`node`/`python`/`rust`/`generic` 预设与 `DetectLanguage`；维护 `SessionGuidelines`、`BuildSessionInstructions`；分离可写命令表 `agents.commands` 与只读审查命令表 `agents.audit_commands`。
- `pkg/config/rules.go`：提供 `ComputeRuleSnapshot`，对 `.loop/config.yaml`、`AGENTS.md` / `agent.md` 及项目本地 `SKILL.md` 计算 SHA-256 映射与确定性总快照哈希。

#### 2. `pkg/state` — 原子状态持久化、轨迹与归档
- `pkg/state/store.go`：以“同目录临时文件 + `Sync` + `os.Rename`”原子读写 `evidence.json`（含 `BaseCommit`、`VerifiedCommit`、`CurrentStageIndex`、`CurrentPhase`、`ProtectedHashes`、`BreakerState`、`PendingResume`、`Execution`、`Stages`、`History`）；以 `omitempty` 方式扩展每轮与执行级遥测字段（耗时、退出码、Prompt/输出字节数、模型标识与规则快照哈希）；提供 `SaveJSON`、`TailLines`。
- `pkg/state/trajectory.go`：追加与读取奖励轨迹 `trajectory.jsonl`（`1.0` / `0.0` / `-1.0`）。
- `pkg/state/archive.go`：清理前原子归档运行文件（含 `evidence.json`、`REPORT.md`、`report.json`、`protected_hashes.json`、`ast_signatures.json`、`trajectory.jsonl`、`changes.patch`、`prompt_*.md`）至主仓库 `.loop/state/<task>/runs/<id>/`，并提供 `LatestArchive`。

#### 3. `pkg/sandbox` — Git Worktree 隔离、集成分支与防作弊
- `pkg/sandbox/git.go`：封装 `Create`、`CreateDAG` / `CreateDAGFrom`、`Checkpoint`、`RollbackToCommit`、`GuardProtected` / `GuardProtectedWithOptions`、`ChangedFiles`、`FileHistory`、`SavePatch`、`Cleanup`，以及用于多节点 `merge_policy: manual` 的集成分支操作（`CurrentBranch`、`BranchExists`、`EnsureBranch`、`MergeCommitIntoBranch`、`MergeBranch`、`DeleteBranch`）与 `AgentProgressProbe`。
- `pkg/sandbox/worktree.go`：`ValidateTaskName`、`WorktreePath`、`FindWorktree`（基于 `git worktree list --porcelain -z` 与 Git 公共目录校验）、安全 DAG 重跑清理（`prepareDAGRetry` / `checkDAGBranch`）与 `info/exclude` 规则维护。

#### 4. `pkg/gate` — 门禁验证、防篡改、AST 反作弊、熔断与诊断
- `pkg/gate/runner.go`：多阶段门禁状态机 `GateRunner`，集成 `tamper`、`astcheck`、`lint_cmd`、防空跑检测、写集合越界检查（`AllowedWriteSet`）、去噪指纹熔断与阶段入口回滚。
- `pkg/gate/tamper.go`：受保护文件 SHA-256 基线计算、执行前验签与自动还原。
- `pkg/gate/astcheck.go`：基于 `go/parser` + `go/ast` 的导出签名锁定与反作弊扫描（拦截 `panic("TODO")`、`t.Skip*`、新增 `//nolint`）。
- `pkg/gate/breaker.go`：日志噪声归一化（`NormalizeErrorLog`）、前 8 字节指纹（`ErrorFingerprint`）与 `CircuitBreaker`（连续 3 次同指纹或连续 2 次篡改触发 `CIRCUIT_TRIPPED`）。
- `pkg/gate/service.go`：`StartTask`、`InitWorktree`、`InitTaskBaselines`、`SyncRequiredDocs`、`CleanupTask`、`CheckMergeReady`、`VerifyTask`、`GenerateTaskReport`。
- `pkg/gate/doctor.go`：`RunDoctor` 与 `CheckAgentExecutable`。

#### 5. `pkg/dag` — 统一 Blueprint 执行引擎
- `pkg/dag/blueprint.go`：`Blueprint` / `NodeSpec` schema 与校验（`Validate` / `ValidateRunnable`，含 `PostRun` 校验）、`EffectiveMergePolicy`（显式缺省 `auto`）、`EffectiveStages`、`WriteSetsOverlap`（含目录前缀重叠）、`FromTaskConfig`（将单任务转为 `merge_policy: manual`、`verify_first: true` 并透传 `PostRun` 的单节点蓝图）。
- `pkg/dag/templates.go`：内置模板注册表与渲染（`single-stage`、`multi-stage`、`parallel-modules`、`refactor-fuzz`）。
- `pkg/dag/state.go`：`BlueprintRunState` / `NodeRunState`（含 `schema_version`、`max_concurrency`、`fail_fast`、`rule_snapshot_hash`、`rule_hashes`、`total_duration_ms`、`post_run`）原子持久化于 `.loop/state/blueprints/<name>/run.json`（支持 `ResolveStateDir` 自定义 `--state-dir`），以及 `WriteFileAtomic`。
- `pkg/dag/postrun.go` / `postrun_windows.go` / `postrun_unix.go`：在主仓库跨平台执行终态 `post_run` 钩子（Windows 通过 `SysProcAttr.CmdLine` 保留引号与 JSON 参数），注入 `LOOPER_*` 环境变量与 `{{...}}` 占位符，解析可选 JSON 评分并按 Advisory / `fail_on_error` / `min_score` 处理退出码。
- `pkg/dag/executor.go`：`Plan` 拓扑波次预览与 `PreflightWarnings`、`ErrAgentPaused`、`resumeInterruptedAgent`、`executeAgentOrPause`、`runVerifyFirstLoop`、`nodeTelemetry`（回填 Agent 耗时/退出码/字节数）、统一 Prompt 构建（注入 `config.BuildSessionInstructions` 与 `required_docs`）。
- `pkg/dag/scheduler.go`：Kahn 拓扑排序（`TopoSort` / `ErrCycleDetected`）、写集合不相交并发调度、`fail_fast` 控制、`merge_policy` 分流、单任务统一写 `run.json` 与 `Execution` 遥测、收尾触发 `post_run`、`CheckProtectedNewTestDeadlock`、`resume` 终态保护与 `Attempts` 累加、`changes.patch` 失败备份。

#### 6. `pkg/report` — 确定性无建议交付报告与对比蒸馏
- `pkg/report/report.go` / `derive.go` / `pitfalls.go` / `render.go`：零 LLM 参与，依据 `evidence.json`、`trajectory.jsonl`、`.loop/SPEC.md` 与 Git 历史生成 `REPORT.md` / `report.json`（含归档只读加载 `LoadArchive`）；人工决策项不包含修复建议。

#### 7. `pkg/adapter` — 外部无头 Agent CLI 适配器
- `pkg/adapter/adapter.go`：支持 `{{PROMPT}}`、`{{PROMPT_FILE}}`、`{{WORKDIR}}` 占位符或 stdin 传参；提供 `Execute`、`ExecuteWithMeta`（返回 `ExecMeta`：模型、耗时、退出码、字节数）与 `ExecuteAudit`，共用 `agents.timeout_sec`（默认 600s）。

#### 8. `pkg/audit` — 只读语义对冲审查
- `pkg/audit/collect.go` / `audit.go` / `parse.go`：汇总提示词与配置资产、脱敏仓库外路径、在严格空临时目录执行只读审查 CLI 并仅从 `stdout` 解析裁决 JSON；存在 `HIGH` 级发现时返回非 0。

#### 9. `pkg/mcp` — stdio MCP Server
- `pkg/mcp/server.go` / `project.go`：暴露 5 个工具（`loop_doctor`、`loop_start`、`loop_verify`、`loop_report`、`loop_cleanup`）与 `loop_workflow` Prompt；`--dir` 固定单项目，否则按 `project_dir` 或唯一本地 MCP Root 解析；内部错误日志严格写入 `os.Stderr`。

---

## 4. 核心执行流

### 4.1 统一 Blueprint / 单任务执行流

```mermaid
flowchart TD
    Entry1["looper run &lt;task&gt;"] --> Conv["FromTaskConfig<br/>单节点 · merge_policy=manual · verify_first=true"]
    Entry2["looper blueprint run / resume<br/>(及 run --blueprint)"] --> Load["LoadBlueprint + ValidateRunnable<br/>+ preflightAgentCLI + CheckBaseBranch"]
    Conv --> Load
    Load --> Sched["Scheduler.Run<br/>Kahn 环检测 + 写集合不相交并发"]
    Sched --> Policy{"merge_policy"}
    Policy -- "manual (多节点)" --> IntBr["EnsureBranch loop/&lt;name&gt;<br/>节点从集成分支派生并在通过后合入"]
    Policy -- "manual (单任务)" --> SingleWT["创建/复用 loop/&lt;task&gt;<br/>通过与停止均保留现场"]
    Policy -- "auto" --> AutoWT["节点从 HEAD 派生<br/>通过即合入当前分支并清理"]
    SingleWT --> Loop["resumeInterruptedAgent?<br/>VerifyFirst 或 AgentFirst + 多阶段门禁"]
    IntBr --> Loop
    AutoWT --> Loop
    Loop --> ErrCheck{"Agent 失败/超时?"}
    ErrCheck -- "是 (manual/单任务)" --> Pause["写入 pending_resume，保留工作树"]
    ErrCheck -- "是 (auto)" --> Patch["保存 changes.patch，归档并清理"]
    ErrCheck -- "否 (PASS)" --> Finish["更新 run.json / 归档 / 合入分流"]
    Pause --> PostRun["post_run 终态钩子 (主仓库)<br/>passed / failed / paused 均触发"]
    Patch --> PostRun
    Finish --> PostRun
```

- `post_run` 钩子脱离已取消的调度上下文独立计时，通过 `LOOPER_*` 环境变量与 `{{REPO_DIR}}` / `{{STATE_DIR}}` / `{{BLUEPRINT_NAME}}` / `{{RUN_JSON}}` / `{{RUN_STATUS}}` 占位符接收运行元数据；默认仅告警不改变退出码，显式设置 `fail_on_error: true` 或 `min_score > 0` 时返回非 0。

- `blueprint resume <name>` 拒绝 `merged` / `cleaned` 终态蓝图，恢复持久化在 `run.json` 中的 `fail_fast` 与 `merge_policy`，跳过已 `passed` 节点，并在暂停节点上复用原工作树与 `pending_resume` 继续执行（累加 `Attempts`）。
- 暂停期间请勿用 `verify` 或 `loop_verify` 查看进度，它们会实际执行验证并清除 `pending_resume`。

### 4.2 多阶段验证与回滚流（`looper verify` / `loop_verify`）

1. 受保护文件检查（`GuardProtected` + SHA-256 `tamper` + Go `astcheck`）与前置文档校验。
2. 执行当前阶段命令（首阶段含 `lint_cmd`），默认启用防空跑检测，可选校验 `AllowedWriteSet`。
3. 通过则 `Checkpoint` 并推进下一阶段（`STAGE_PASSED`）或完成（`PASS` 并生成 `REPORT.md`）。
4. 失败则更新去噪错误指纹熔断器（连续 3 次同指纹或连续 2 次篡改优先硬停 `STOP_CIRCUIT_BREAKER`）；普通任务可选触发 `stop_on_same_error` / `rollback_on_regression` 回滚至 `EntryCommit`，非阻断阶段（`continue_on_fail: true`）回滚后可推进（`STAGE_ROLLED_BACK`）。

### 4.3 只读提示词对冲审查流（`looper audit`）

1. `collect.go` 汇总规则、规格、配置与项目/可选全局 `SKILL.md` 并对仓库外路径脱敏。
2. `audit.go` 将提示词写到空工作目录外，在严格空临时目录调用 `adapter.ExecuteAudit`。
3. `parse.go` 从 `stdout` 提取裁决 JSON；存在 `HIGH` 级发现时置 `HasHighRisk = true` 并以非 0 退出码阻断。

---

## 5. 目标仓库运行期数据布局

```text
target-repo/
└── .loop/
    ├── config.yaml
    ├── SPEC.md
    ├── AGENTS.md
    ├── DESIGN.md                         # 默认要求，用户准备
    ├── TEST_PLAN.md                      # 默认要求，用户准备
    ├── state/
    │   ├── blueprints/<bp-name>/
    │   │   └── run.json                  # 蓝图运行态（可通过 --state-dir 自定义目录）
    │   └── <task>/
    │       └── runs/<UTC时间戳-随机>/     # 清理前自动归档（含 changes.patch / cleanup.json）
    └── worktrees/
        └── <task>/                       # 分支 loop/<task>（DAG 节点为 dag-<node-id>）
            └── .loop/state/<task>/
                ├── evidence.json         # 阶段、历史、熔断状态与可选 pending_resume
                ├── protected_hashes.json # 受保护文件 SHA-256 基线
                ├── ast_signatures.json   # Go 导出签名基线
                ├── trajectory.jsonl      # 门禁奖励轨迹 (1.0 / 0.0 / -1.0)
                ├── prompt_<n>.md         # 轮次修复提示词
                └── REPORT.md             # 确定性无建议交付报告
```

- 项目内 `.loop/worktrees` 与 `.loop/state` 通过本地 Git `info/exclude` 忽略。
- `CheckMergeReady` 要求每个配置阶段为 `passed` 或（`continue_on_fail: true` 且 `rolled_back`），报告文件存在，任务工作树干净且 `HEAD` 匹配 `verified_commit`。
- `report` 在活动工作树和本地活动证据均不存在时回退读取最近一次归档，历史归档不参与重新执行、恢复或合入授权。
