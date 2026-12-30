# Looper Blueprint 使用与验证指南

`looper` 使用统一的 **Blueprint 执行引擎（`pkg/dag`）** 承载单任务闭环与多模块并发调度。本指南介绍日常用法、关键配置选项与可复现的验证命令。

---

## 一、两种使用方式

### 1. 单任务模式（零蓝图成本）
`looper run <task>` 会在内部隐式转换为单节点 Blueprint（`merge_policy: manual`、`verify_first: true`，保留原始任务名 `<task>` 与分支 `loop/<task>`）：

```bash
# CLI 外循环
looper init --lang go
# 准备并提交非空 .loop/SPEC.md、.loop/DESIGN.md、.loop/TEST_PLAN.md
looper doctor --json
looper audit --dir . --agent codex   # 可选：只读语义对冲审查
looper run feat-order --agent codex
looper report --task feat-order
looper cleanup feat-order --merge
```

MCP 内循环（Cursor / Claude Code / Codex / Antigravity）：
1. 注册 `looper mcp`（按请求传 `project_dir`，或 `looper mcp --dir <仓库>` 固定单项目）。
2. 加载 Prompt `loop_workflow`。
3. 依次调用：`loop_start` → 修改代码 → `loop_verify` → `loop_report` → `loop_cleanup(merge=true)`。

### 2. 显式 Blueprint 模式（多模块并发与全生命周期）

```bash
# 查看内置模板：single-stage / multi-stage / parallel-modules / refactor-fuzz
looper blueprint init --list-templates

# 从模板生成（默认 BLUEPRINT.yaml，支持 --lang / --name / --force）
looper blueprint init --template parallel-modules --name rate-limiter

# 校验 Schema、环检测、base_branch、required_docs 与 protect_new_files 死锁
looper blueprint validate BLUEPRINT.yaml

# 预览拓扑顺序、并发波次、写集合串行边与预检告警
looper blueprint plan BLUEPRINT.yaml

# 执行（支持 --agent、--merge-policy auto|manual、--fail-fast、--max-concurrency、--state-dir）
looper blueprint run BLUEPRINT.yaml --agent codex --merge-policy manual

# 查看状态 / 拓扑进度图 / 断点续跑 / 审阅后合入清理
looper blueprint status rate-limiter
looper blueprint graph rate-limiter                  # ASCII 波次拓扑图（支持 --watch 2s / --format ascii|mermaid|json / --json / --max-concurrency / --state-dir）
looper blueprint resume rate-limiter --agent codex
looper blueprint cleanup rate-limiter --merge
```

> 兼容入口：`looper run --blueprint <path>` 仍保留并委托给 `looper blueprint run <path>`（支持 `--fail-fast` 与 `--agent`）。

---

## 二、Blueprint 关键字段说明

```yaml
version: "1"
name: "rate-limiter-module"
# base_branch: "main"          # 可选，必须与当前分支一致
max_concurrency: 3
# fail_fast: true              # 可选，默认 true；false 时仅跳过失败节点的下游依赖
merge_policy: "manual"         # 可选，显式蓝图默认 auto；manual 通过 loop/<name> 集成分支人工合入
# lint_cmd: "go vet ./..."     # 可选，蓝图级 lint 命令
# required_docs:               # 可选，蓝图级前置文档校验与保护
#   - ".loop/SPEC.md"
# post_run:                    # 可选，终态钩子（passed/failed/paused 均在主仓库触发）
#   cmd: 'evaluator score --repo "{{REPO_DIR}}" --run-json "{{RUN_JSON}}" --format json'
#   timeout_sec: 120           # 默认 120s
#   fail_on_error: false       # 默认 Advisory 观测模式，不改变 looper 退出码
#   min_score: 0               # >0 时解析 stdout JSON 的 final_score，低于阈值返回非 0

nodes:
  - id: "N1_REDIS_STORE"
    description: "实现 Redis 存储层"
    depends_on: []
    write_set: ["pkg/store/redis/"]
    gate_cmd: "go test -race -v ./pkg/store/redis/..."
    # allow_empty_tests: true  # 可选，放行零项测试（兼容别名 allow_empty）

  - id: "N2_RULE_PARSER"
    description: "实现多阶段规则解析"
    depends_on: []
    write_set: ["pkg/rule/"]
    # verify_first: true       # 可选，默认 false（先调 Agent）；true 为先验后修
    # stop_on_same_error: true # 可选，显式 DAG 节点默认 false
    # rollback_on_regression: true
    stages:                    # 与 gate_cmd 二选一
      - name: "unit"
        cmd: "go test -v -count=1 ./pkg/rule/..."
      - name: "smoke"
        cmd: "go test -v -tags=smoke -count=1 ./pkg/rule/..."
        continue_on_fail: true
```

---

## 三、`post_run` 终态钩子与观测契约

`post_run` 可配置在 `.loop/config.yaml` 或 `BLUEPRINT.yaml` 顶层（蓝图级配置优先）。钩子在运行达到 `passed`、`failed` 或 `paused` 后于主仓库执行一次，绝不进入节点 Worktree 或触发 Agent 重试。

**注入的环境变量与模板占位符**：

| 环境变量 | 占位符 | 说明 |
| :--- | :--- | :--- |
| `LOOPER_REPO_DIR` | `{{REPO_DIR}}` | 主仓库根目录 |
| `LOOPER_STATE_DIR` | `{{STATE_DIR}}` | 状态目录（默认 `.loop/state`） |
| `LOOPER_BLUEPRINT_NAME` | `{{BLUEPRINT_NAME}}` | 蓝图名或单任务名 |
| `LOOPER_RUN_JSON` | `{{RUN_JSON}}` | 本次运行的 `run.json` 路径 |
| `LOOPER_RUN_STATUS` | `{{RUN_STATUS}}` | `passed` \| `failed` \| `paused` |
| `LOOPER_SINGLE_TASK` | — | `true` \| `false` |

若命令 `stdout`（或最后一行）输出包含 `raw_score` / `final_score` 的 JSON 对象，`looper` 会自动将其回填至 `run.json` 的 `post_run` 字段；设置 `min_score > 0` 时，分数缺失或低于阈值将返回非 0 退出码。

**配套遥测字段（均为 `omitempty`）**：
- `run.json`：`schema_version`、`max_concurrency`、`total_duration_ms`、`rule_snapshot_hash`、`rule_hashes`、`post_run`；
- `evidence.json`：`Execution` 新增 `agent_model`、`duration_ms`、`rule_snapshot_hash`、`rule_hashes`、`total_prompt_bytes`、`total_stdout_bytes`、`total_stderr_bytes`；`RoundRecord` 新增 `gate_duration_ms`、`agent_duration_ms`、`agent_exit_code`、`prompt_bytes`、`stdout_bytes`、`stderr_bytes`。

---

## 四、核心不变量与可运行验证命令

| 工程保障 | 实现位置 | 验证命令 |
| :--- | :--- | :--- |
| **I1：SHA-256 防篡改与还原** | `pkg/gate/tamper.go` | `go test -v -run "TestTamper|TestGateRunner_FailsAndRestoresOnTamperedProtectedFile" ./pkg/gate/...` |
| **Go AST 签名锁定与反作弊** | `pkg/gate/astcheck.go` | `go test -v -run "TestASTCheck|TestGateRunner_BlocksOnASTAntiCheatViolation" ./pkg/gate/...` |
| **去噪指纹与 `CIRCUIT_TRIPPED` 熔断** | `pkg/gate/breaker.go` | `go test -v -run "TestErrorFingerprint_IgnoresVolatileNoise|TestCircuitBreaker" ./pkg/gate/...` 与 `go test -fuzz=FuzzNormalize -fuzztime=5s ./pkg/gate/...` |
| **I2：Kahn 环检测与写集合不相交并发** | `pkg/dag/blueprint.go`、`scheduler.go` | `go test -v -run "TestScheduler_DisjointConcurrencyAndPrefixSerialization|TestTopoSort_CycleDetection" ./pkg/dag/...` 与 `go test -fuzz=FuzzDAG -fuzztime=5s ./pkg/dag/...` |
| **I3：原子状态落盘与归档隔离** | `pkg/state/store.go`、`archive.go` | `go test -v ./pkg/state/...` |
| **MCP 协议纯净与熔断状态透出** | `pkg/mcp/server.go` | `go test -v -run "TestLoopVerify_ExposesBreakerStateAndKeepsStdoutClean" ./pkg/mcp/...` |
| **对比轨迹蒸馏报告** | `pkg/report/pitfalls.go` | `go test -v -run "TestGenerate_IncludesDistilledPitfallsFromTrajectory" ./pkg/report/...` |
| **单任务隐式蓝图与断点续跑** | `pkg/dag/single_task_test.go`、`cmd/blueprint_test.go` | `go test -v -run "TestSingleTask|TestBlueprintCmd" ./pkg/dag/... ./cmd/...` |
| **`post_run` 钩子与规则快照哈希** | `pkg/dag/postrun.go`、`pkg/config/rules.go` | `go test -v -run "TestScheduler_PostRunHookLifecycle|TestBlueprintValidate_PostRun|TestParseScoreEnvelope" ./pkg/dag/...` 与 `go test -v -run TestComputeRuleSnapshot ./pkg/config/...` |

一键验收目标（[Makefile](../Makefile)）：

```bash
make vet          # 静态检查
make test         # 全量单测（-count=1）
make test-race    # 竞态检测（需本机具备可用的 CGO/GCC 工具链）
make fuzz         # FuzzNormalize (./pkg/gate/...) + FuzzDAG (./pkg/dag/...)
make cross-build  # Windows + Linux 双平台交叉编译
make verify-all   # 串联 vet + test-race + fuzz + cross-build
```

> 注：CI（[.github/workflows/ci.yml](../.github/workflows/ci.yml)）在 Ubuntu 与 Windows 矩阵上执行 `go vet ./...` 与 `go test -v -count=1 ./pkg/...`。
