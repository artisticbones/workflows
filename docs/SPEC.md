# SPEC: looper (CLI + MCP 双模式闭环执行引擎)

> 来源：提取自 `https://share.gemini.google/CkUpPh4oxO6q`（《Vibe Coding 循环工程工作流设计》）

## 1. 背景与目标 (Context & Goal)
- **解决的问题**：AI 编程在编码执行阶段容易出现偷改测试用例、上下文腐烂、陷入同错死循环以及污染主工作区等问题；同时外部脚本模式（Outer Loop）与客户端对话模式（Inner Loop）割裂。
- **核心目标**：使用 Go 构建一个无依赖单二进制工具 `looper`，通过“一套内核 + 双模式入口（CLI 外循环 + stdio MCP Server 内循环）”，提供确定性的门禁验收、防作弊回滚、熔断与 Git Worktree 沙箱隔离能力。

## 2. 边界与约束 (Scope & Constraints)
- **In Scope（本次包含）**：
  - **M1（硬裁判内核）**：`init`、`doctor`、`verify` 命令；`.loop/config.yaml` 解析；`.loop/state/<task>/evidence.json` 证据持久化；受保护文件防篡改回滚；Lint/Test 门禁执行与同错 Hash 熔断。
  - **M2（MCP 客户端接入）**：`looper mcp`（stdio 模式），暴露核心 Tool 与工作流 Prompt。
  - **M3（沙箱与无人值守）**：`start`、`run`、`cleanup` 命令；Git Worktree 隔离；失败数上升退化回滚；外部无头 Agent CLI 适配器（`claude` / `gemini` / `codex` / `aider`）。
- **Out of Scope（严禁触碰）**：
  - 不做 Web 控制台、不做 GUI/桌面自动化操作。
  - 不引入 LLM-as-Auditor（默认仅使用零 Token 确定性门禁）。
  - 不依赖外部数据库或 Redis，所有运行态仅使用本地 JSON 文件持久化。
- **技术约束**：
  - 语言与依赖：Go 1.22+；仅允许引入 `github.com/spf13/cobra`、`gopkg.in/yaml.v3`、`github.com/mark3labs/mcp-go`。
  - 跨平台兼容：同时兼容 Windows（PowerShell / Git Bash）与 Linux/macOS。路径拼接一律使用 `filepath.Join`；外部命令执行一律使用 `exec.CommandContext` 实现超时控制，并按 `runtime.GOOS` 选择 Shell（Windows 使用 `cmd /C` 或检测 `sh`，Unix 使用 `sh -c`）。
  - 错误处理：使用 `fmt.Errorf("...: %w", err)` 包装错误，严禁在业务逻辑中 `panic`。

## 3. 核心需求 (EARS 语法)

### M1: 硬裁判内核
- **REQ-01 (初始化与自检)**：WHEN 用户执行 `looper init`，THE SYSTEM SHALL 在当前仓库生成 `.loop/config.yaml`、`.loop/SPEC.md` 和 `.loop/AGENTS.md`（若已存在则跳过不覆盖）。WHEN 用户执行 `looper doctor`，THE SYSTEM SHALL 检查 `git` 可用性、当前目录是否为 Git 仓库、配置文件是否合法、测试命令是否可执行，并输出结构化检查报告。
- **REQ-02 (防作弊回滚)**：WHEN `looper verify` 启动时，THE SYSTEM SHALL 先检查 `git diff --name-only`；IF 存在匹配 `gates.protected_regex` 的文件被修改，THE SYSTEM SHALL 立即执行 `git checkout -- <file>` 强制回滚该文件，并将文件名记录到 `violated_files`。
- **REQ-03 (门禁与熔断)**：WHEN 执行 `looper verify --task <name>`，THE SYSTEM SHALL 按序带超时运行 `lint_cmd`（若非空）与 `test_cmd`，统计失败用例数，截取输出末尾 80 行计算 SHA-256 Hash：
  - IF 全部退出码为 0，THE SYSTEM SHALL 输出决策 `PASS`。
  - IF 当前 `ErrorHash` 与上一轮记录完全相同且 `stop_on_same_error=true`，THE SYSTEM SHALL 输出决策 `STOP_CIRCUIT_BREAKER`。
  - IF 当前轮次达到 `max_rounds`，THE SYSTEM SHALL 输出决策 `STOP_MAX_ROUNDS`。
  - OTHERWISE，THE SYSTEM SHALL 输出决策 `RETRY`，并将截断报错与证据持久化至 `.loop/state/<task>/evidence.json`。

### M2: 客户端 MCP 接入
- **REQ-04 (MCP Server)**：WHEN 执行 `looper mcp`，THE SYSTEM SHALL 以 stdio 模式启动 MCP Server，并暴露：
  - Tools：`loop_doctor`、`loop_verify(task_name)`、`loop_start(task_name)`、`loop_cleanup(task_name, merge, force)`。
  - Prompt：`loop_workflow`（返回防打断闭环指令，要求 Agent 改完代码后必须调用 `loop_verify`，仅在 `PASS` 或 `STOP_*` 时停止）。

### M3: 沙箱与外循环
- **REQ-05 (Worktree 沙箱与退化回滚)**：WHEN 执行 `looper start <task>`，THE SYSTEM SHALL 创建独立目录 `../wt-<task>` 及分支 `loop/<task>`，同步 `.loop/` 目录并创建初始快照 Commit。WHEN 外循环中本轮失败用例数大于历史最优失败数且 `rollback_on_regression=true`，THE SYSTEM SHALL 执行 `git reset --hard HEAD` 回滚本轮改动并标记 `rolled_back=true`。
- **REQ-06 (外循环与清理)**：WHEN 执行 `looper run <task> [--agent <name>]`，THE SYSTEM SHALL 在 worktree 中循环执行“调用 `Verify` → 若 `RETRY` 则组装无状态 Prompt 调用外部 Agent CLI → 再次 `Verify`”，直到 `PASS` 或触发 `STOP_*`。WHEN 执行 `looper cleanup <task> [--merge|--force]`，THE SYSTEM SHALL 按模式合并分支、移除 worktree 目录并删除临时分支 `loop/<task>`。

## 4. 接口与数据契约 (Interface & Data Contract)

### 4.1 核心目录结构
```text
looper/
├── main.go
├── cmd/                # root.go, init.go, doctor.go, start.go, verify.go, run.go, cleanup.go, mcp.go
└── internal/
    ├── config/         # config.go (.loop/config.yaml 加载与默认生成)
    ├── state/          # store.go (.loop/state/<task>/evidence.json 读写)
    ├── sandbox/        # git.go (Worktree 管理、Checkpoint、Rollback、GuardProtected)
    ├── gate/           # runner.go (门禁执行、失败计数、Hash 熔断)
    ├── adapter/        # adapter.go (外部 CLI 无头调用)
    └── mcp/            # server.go (mcp-go stdio 服务)
```

### 4.2 `.loop/config.yaml` 配置契约
```yaml
version: "1"

gates:
  timeout_sec: 120
  lint_cmd: "golangci-lint run ./..."
  test_cmd: "go test -v -race ./..."
  protected_regex:
    - '^\\.loop/SPEC\\.md$'
    - '_test\\.go$'

circuit_breaker:
  max_rounds: 5
  stop_on_same_error: true
  rollback_on_regression: true

agents:
  default: "claude"
  roles:
    gen_test: "claude"
    fix_code: "gemini"
  commands:
    claude: ["claude", "-p", "{{PROMPT}}", "--permission-mode", "acceptEdits"]
    gemini: ["gemini", "-p", "{{PROMPT}}", "-y"]
    codex:  ["codex", "exec", "{{PROMPT}}"]
```

### 4.3 `VerifyResult` JSON 契约（`looper verify --json` 与 MCP `loop_verify` 共用）
```json
{
  "round": 1,
  "decision": "PASS | RETRY | STOP_CIRCUIT_BREAKER | STOP_MAX_ROUNDS",
  "passed": false,
  "failure_count": 2,
  "error_hash": "sha256_hex_string",
  "error_tail": "last 80 lines of output",
  "violated_files": ["internal/gate/runner_test.go"],
  "rolled_back": false,
  "actionable_advice": "Concrete next instruction for the agent"
}
```

## 5. 验收测试用例 (Acceptance Criteria - BDD)
所有核心模块必须编写表驱动单元测试（Table-Driven Tests），用例名包含对应 `AC-xx` 编号：

| 用例 ID | 场景 (Scenario) | 前置条件 (Given) | 触发动作 (When) | 预期结果 (Then) |
| :--- | :--- | :--- | :--- | :--- |
| `AC-01` | 配置默认生成与解析 | 空临时目录 | 调用 `config.InitDefault()` 并 `Load()` | 生成合法 YAML，反序列化后 `max_rounds=5` 且包含默认受保护正则 |
| `AC-02` | 防作弊强制回滚 | 临时 Git 仓库中 `foo_test.go` 被修改 | 调用 `sandbox.GuardProtected()` | 返回 `["foo_test.go"]`，且 `git status` 显示该文件已恢复未修改 |
| `AC-03` | 门禁全绿判定 | `test_cmd` 返回退出码 0 | 调用 `gate.Verify()` | `Passed=true`，`Decision="PASS"`，证据写入 `evidence.json` |
| `AC-04` | 同错 Hash 熔断 | 第 1 轮与第 2 轮 `test_cmd` 输出完全相同的错误 | 连续调用两次 `gate.Verify()` | 第 1 轮返回 `RETRY`，第 2 轮返回 `STOP_CIRCUIT_BREAKER` |
| `AC-05` | 最大轮次熔断 | `max_rounds=2`，每轮报错内容不同 | 连续调用 2 次 `gate.Verify()` | 第 2 轮返回 `STOP_MAX_ROUNDS` |
| `AC-06` | 命令超时控制 | `timeout_sec=1`，`test_cmd` 休眠 5 秒 | 调用 `gate.Verify()` | 在 ~1 秒内中止并返回非 `PASS` 结果，不无限挂起 |
| `AC-07` | Worktree 创建与清理 | 临时 Git 仓库 | 依次调用 `sandbox.Create()` 和 `sandbox.Cleanup(force=true)` | 创建独立目录与 `loop/<task>` 分支；清理后目录与分支均不存在 |
| `AC-08` | MCP Server 工具注册 | 初始化 `mcp.NewServer()` | 检查已注册 Tools 与 Prompts | 包含 `loop_doctor`、`loop_verify`、`loop_start`、`loop_cleanup` 及 `loop_workflow` |

## 6. 确定性门禁命令 (Verification)
```bash
go vet ./...
go test -v -race ./...
go build -o looper .
```
