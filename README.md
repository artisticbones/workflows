<div align="center">

# looper

**面向 AI Coding Agent 的确定性闭环执行底座（Execution Harness）**

*Write Code. Pass Every Gate. Ship with Confidence.*

[![Go](https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square&logo=go)](https://go.dev/)
[![MCP](https://img.shields.io/badge/MCP-stdio%20Server-6E56CF?style=flat-square)](https://modelcontextprotocol.io/)
[![Agents](https://img.shields.io/badge/BYOA-Claude%20%7C%20Codex%20%7C%20Gemini%20%7C%20Cursor-10B981?style=flat-square)](#supported-agents)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg?style=flat-square)](LICENSE)

**一个无依赖 Go 单二进制工具 + 可一键移植的 5 层自动化测试架子。**  
无论你在 IDE 对话框里写代码，还是在终端挂机跑批，`looper` 用确定性的编译、单测、防作弊回滚与熔断机制，把模糊的 Vibe Coding 变成**高一次通过率、高交付成功率**的工程闭环。

[快速开始](#-快速开始) • [为什么需要 looper](#-为什么需要-looper) • [双模式运行](#-双模式运行cli--mcp) • [五层测试架子](#-五层自动化测试架子) • [一键移植](#-一键移植到其他-go-项目)

</div>

---

## 为什么需要 `looper`？

AI 编程容易失控的本质是**开环生成**：人给需求 → AI 写代码 → 偷偷删改测试凑通过 / 在同一报错上死循环 / 污染主工作区。

在研发流水线上，`looper` 守在 `grill-me`（需求收敛）与 `OpenSpec`（规范管理）的下游，扮演**零妥协的确定性裁判**：

```text
[模糊想法] ──▶ grill-me (意图收敛) ──▶ OpenSpec (规范与任务) ──▶ looper (确定性闭环交付)
                                                                       │
                  ┌────────────────────────────────────────────────────┘
                  ▼
      Git Worktree 物理隔离 ──▶ 5 层硬门禁校验 ──▶ 防偷改测试回滚 ──▶ 同错 Hash 熔断 ──▶ 绿灯合并
```

- **BYOA（Bring Your Own Agent）**：不绑定任何特定模型或客户端，原生支持 **Claude Code、Codex CLI、Gemini CLI、Cursor、Windsurf、Aider**。
- **物理防作弊**：`looper verify` 每次校验前先检查 `git diff`，一旦发现受保护的 `*_test.go` 或 `.loop/SPEC.md` 被修改，立即 `git checkout` 强制回滚。
- **双保险熔断与退化回滚**：连续两轮出现相同报错 Hash 立即熔断（`STOP_CIRCUIT_BREAKER`）；失败用例数不降反升自动 `git reset --hard HEAD` 回滚。

---

## Supported Agents

| 运行模式 | 适用工具 | 接入方式 | 典型场景 |
| :--- | :--- | :--- | :--- |
| **内循环模式（MCP Server）** | Cursor、Claude Code、Gemini CLI、Windsurf | 配置 `looper mcp` | 日常对话式开发，改完代码由 Agent 自动调用 `loop_verify` 闭环 |
| **外循环模式（Headless CLI）** | `claude`、`codex`、`gemini`、`aider` | 运行 `looper run <task>` | 复杂功能 / 重构无人值守挂机，每轮清空上下文防污染 |

---

## 双模式运行（CLI + MCP）

同一份核心引擎（`internal/gate` + `internal/sandbox` + `internal/state`），同时提供两种入口：

### 模式 A：作为 MCP Server 接入日常对话（推荐）

在你的客户端（如 Gemini CLI `~/.gemini/settings.json`、Claude Code 或 Cursor）中添加：

```json
{
  "mcpServers": {
    "looper": {
      "command": "/path/to/looper",
      "args": ["mcp"]
    }
  }
}
```

接入后自动获得 4 个确定性工具与 1 个工作流 Prompt：
- `loop_doctor`：检查 Git 环境与 `.loop/config.yaml` 健康状态
- `loop_start(task_name)`：拉起独立 `../wt-<task>` Worktree 沙箱
- `loop_verify(task_name)`：执行防作弊检查 + Lint/Test 门禁 + 熔断判定，返回结构化 `VerifyResult` JSON
- `loop_cleanup(task_name, merge, force)`：合并绿灯分支并清理沙箱
- `loop_workflow`（Prompt）：防打断闭环指令模板

### 模式 B：终端外循环无人值守

```bash
# 1. 初始化配置与 Spec 模板
looper init
looper doctor

# 2. 启动外循环（自动拉起 Worktree 沙箱，每轮无状态喂精简报错）
looper run feat-order --agent codex

# 3. 门禁全绿后合并回主分支并清理沙箱
looper cleanup feat-order --merge
```

---

## 快速开始

### 环境要求
- **Go 1.25+**（或使用 Go Toolchain 自动切换）
- **Git**（用于 Worktree 沙箱隔离与防篡改校验）
- **Docker**（可选，仅运行集成自测 `make test-integration` 时需要）

### 构建与自检

```bash
# 编译二进制
go build -o looper .

# 运行自身全部单元测试（含 AC-01 ~ AC-08 验收用例）
make test-gate

# 初始化并自检
./looper init
./looper doctor
```

---

## 五层自动化测试架子

本仓库配套了一套开箱即用的 **5 层测试漏斗**，写完代码后按漏斗从上往下跑，把问题拦截在成本最低的阶段：

| 层级 | 命令 | 隔离标签 | 依赖环境 | 核心目标 |
| :--- | :--- | :--- | :--- | :--- |
| **L1 单元测试** | `make test-unit` | 无 | 全 Mock（Interface 隔离） | 秒级验证核心逻辑、边界条件与错误码 |
| **L2 集成自测** | `make test-integration` | `integration` | `test/docker-compose.test.yml` | 验证真实 Postgres / Redis 交互与事务 |
| **L3 端到端测试** | `make test-e2e` | `e2e` | 运行中的服务 (`BASE_URL`) | 验证完整业务链路（登录 → 下单 → 查询） |
| **L4 冒烟测试** | `make test-smoke` | `smoke` | 已构建产物 (`BASE_URL`) | 校验 `/healthz` 状态码、响应体与 SLA 耗时 (`<500ms`) |
| **L5 AB 对比测试** | `make test-ab` | 无 | `-envA` 与 `-envB` | 双环境同参回放，自动忽略 `$.trace_id` 等动态字段 |

---

## 一键移植到其他 Go 项目

本测试架子采用**非侵入式设计**，可一键复制到任意现有 Go 仓库（幂等执行，绝不覆盖你已有的业务测试与 Spec）：

```powershell
# Windows PowerShell
.\scripts\install.ps1 D:\Projects\my-go-service
```

```bash
# Linux / macOS / Git Bash
./scripts/install.sh /path/to/my-go-service
```

移植脚本会自动帮你落盘 `AGENTS.md`、`Makefile`、`test/` 五层骨架并配置 `.gitignore`；如需自定义包路径或冒烟阈值，直接在目标仓库 `Makefile` 中覆盖变量即可：

```makefile
UNIT_PKG := ./pkg/... ./internal/...
BASE_URL := http://localhost:9000
SMOKE_HEALTH_PATH := /api/health
SMOKE_SLA_MS := 300
```

---

## 运行态数据与目录结构

`looper` 不会向系统全局目录写入任何数据，所有运行态中间产物均收敛在项目本地并已默认 `.gitignore`：

- **验证证据**：`<工作区>/.loop/state/<task>/evidence.json`（记录每轮 `failure_count`、`error_hash`、`violated_files`）
- **外循环 Prompt**：`../wt-<task>/.loop/state/<task>/prompt_<round>.md`（随 `looper cleanup` 一并销毁）
- **隔离沙箱**：同级目录 `../wt-<task>` 与临时分支 `loop/<task>`

```text
.
├── main.go / cmd/              # Cobra CLI 入口 (init/doctor/start/verify/run/cleanup/mcp)
├── internal/
│   ├── config/                 # .loop/config.yaml 解析与默认生成
│   ├── state/                  # evidence.json 证据持久化
│   ├── sandbox/                # Git Worktree 沙箱与防作弊回滚
│   ├── gate/                   # 门禁执行、超时进程树清理、Hash 熔断
│   ├── adapter/                # 外部无头 Agent CLI 适配
│   ├── mcp/                    # stdio MCP Server
│   └── sample/                 # 表驱动单测示例
├── test/                       # 5 层测试架子 (compose / integration / e2e / smoke / diff)
├── scripts/                    # 跨平台一键移植脚本 (install.ps1 / install.sh)
├── docs/                       # SPEC.md 与 TEST_PLAN.md
├── AGENTS.md                   # 仓库级防打断与防作弊规范
└── Makefile                    # 五层测试与门禁入口
```

---

## License

本项目基于 [MIT License](LICENSE) 开源。
