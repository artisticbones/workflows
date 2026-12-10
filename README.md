<div align="center">

# looper

**面向多语言 AI Coding Agent 的确定性多阶段闭环执行底座（Execution Harness）**

*Write Code. Pass Every Stage. Ship with Confidence.*

[![Go](https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square&logo=go)](https://go.dev/)
[![MCP](https://img.shields.io/badge/MCP-stdio%20Server-6E56CF?style=flat-square)](https://modelcontextprotocol.io/)
[![Agents](https://img.shields.io/badge/BYOA-Claude%20%7C%20Codex%20%7C%20Gemini%20%7C%20Cursor-10B981?style=flat-square)](#supported-agents)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg?style=flat-square)](LICENSE)

**一个跨平台 Go 单二进制工具（CLI + stdio MCP 双模式）。**  
在 coding 完成后自动驱动 **单元测试 → Mock 测试 → 冒烟测试 → 端到端测试（E2E）** 多阶段过关与自修复；一旦触发**循环打补丁**自动整阶段撤销，并在结束时生成**确定性、无建议方案的交付与人工决策报告（`REPORT.md`）**。

[核心思想](#核心思想硬约束与软约束分层) • [多阶段流水线](#多阶段过关与循环打补丁撤销) • [交付报告](#确定性无建议交付报告looper-report) • [快速开始](#快速开始) • [双模式运行](#双模式运行cli--mcp) • [对冲审查](#提示词与命令对冲审查looper-audit)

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
  • 受保护文件回滚 (文档/测试)       • 沿用代码本身风格
  • 多阶段门禁 & 防空跑检测          • 最小改动，不增无谓抽象
  • 循环打补丁检测 & 整阶段撤销      • 只关心分配到的任务 (+ 用户 AGENTS.md)
  • 合入终审卡口 (cleanup --merge)   • 确定性无建议交付报告 (REPORT.md)
```

---

## 多阶段过关与循环打补丁撤销

`.loop/config.yaml` 默认按目标项目语言（Go / Node / Python / Rust / Generic）生成有序 `stages`：

```yaml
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
- **独立轮次配额**：每个阶段独立享有 `max_rounds`（默认 5 轮）自修复机会，持久化在 `.loop/state/<task>/evidence.json`。
- **循环打补丁检测（命中任一条即整阶段撤销回 `EntryCommit`）**：
  1. `PATCH_LOOP_OSCILLATION`：报错 Hash 在本阶段历史中重复出现（覆盖 `A → A` 与 `A → B → A` 震荡）；
  2. `PATCH_LOOP_REGRESSION`：失败用例数不降反升（退化）；
  3. `PATCH_LOOP_SAME_FILES`：连续两轮改动完全相同的这批文件但失败数未下降。
- **高完成度推进**：若被撤销阶段配置了 `continue_on_fail: true`，则撤销该阶段补丁、记入人工决策清单并继续推进后续阶段；否则中止流水线并生成最终报告。

---

## 确定性无建议交付报告（`looper report`）

流水线结束（全绿或阻断）时自动生成 `.loop/state/<task>/REPORT.md`（也可随时执行 `looper report --task <name> [--json]` 或调用 MCP `loop_report`）：

- **零 LLM 参与**：全部数据来自 `.loop/config.yaml`、`evidence.json`、`.loop/SPEC.md` 与 Git 历史对象，结果 100% 确定可复现。
- **呈现内容**：
  - **总体完成情况**：完成度百分比（已通过阶段 / 总阶段）与各阶段状态表；
  - **需要人工干预的决策项**：对应功能（提取自 `.loop/SPEC.md` + 失败用例名）、阻塞/撤销原因、**是否涉及历史原因**（基于 Git 校验涉及文件是否在任务基线前已存在及最近历史提交）、失败现场摘要。
- **严禁输出建议方案**：报告模板从结构上不包含任何修复/决策建议，把关键决策权完整留给人工思考。

---

## Supported Agents

| 运行模式 | 适用工具 | 接入方式 | 典型场景 |
| :--- | :--- | :--- | :--- |
| **内循环模式（MCP Server）** | Cursor、Claude Code、Gemini CLI、Windsurf | `looper mcp --dir <目标仓库>` | 日常对话式开发，通过 `loop_workflow` 注入会话指令，改完后调 `loop_verify` |
| **外循环模式（Headless CLI）** | `claude`、`codex`、`gemini` | `looper run <task> --dir <目标仓库>` | 复杂功能 / 重构无人值守挂机，每轮清空上下文防污染 |

---

## 快速开始

```bash
# 安装（产物名称为 looper）
go install github.com/artisticbones/workflows/cmd/looper@latest

# 在目标项目中初始化（自动探测 go/node/python/rust，支持自定义 AGENTS.md）
looper init --dir /path/to/your-project --lang auto --agents ./my-agent.md

# 环境与配置自检（支持 --json）
looper doctor --dir /path/to/your-project --json

# 审查 AGENTS.md / SKILL.md / SPEC.md 与 config.yaml 是否存在规则对冲
looper audit --dir /path/to/your-project

# 按序推进当前阶段（或指定 --stage）
looper verify --dir /path/to/your-project --task feat-order --json

# 查看/导出交付报告
looper report --dir /path/to/your-project --task feat-order
```

---

## 双模式运行（CLI + MCP）

### 模式 A：作为 MCP Server 接入日常对话（推荐）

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
- **Tools**：`loop_doctor`、`loop_start(task_name)`、`loop_verify(task_name, stage?)`、`loop_report(task_name)`、`loop_cleanup(task_name, merge, force)`
- **Prompt**：`loop_workflow(agents_file?)`（注入精简会话指令并动态加载用户 `AGENTS.md`）

### 模式 B：终端外循环无人值守

```bash
looper run feat-order --dir /path/to/target-project --agent codex
looper report --dir /path/to/target-project --task feat-order
looper cleanup feat-order --dir /path/to/target-project --merge
```

---

## 提示词与命令对冲审查（`looper audit`）

在黑盒执行前，汇总目标项目的 `SessionGuidelines`、`AGENTS.md`、`SKILL.md`、`SPEC.md` 与 `.loop/config.yaml`，在**独立空临时目录**中调用指定 Agent CLI 做**只读语义对冲审查**（彻底杜绝误改目标项目代码，且无需维护脆弱的硬编码正则）：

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
│   ├── state/          # .loop/state/<task>/{evidence.json, prompt_<n>.md, REPORT.md}
│   ├── sandbox/        # Git Worktree 沙箱、防篡改回滚、变更文件与历史提交查询
│   ├── gate/           # 多阶段状态机、循环打补丁检测、Doctor 自检与超时进程树清理
│   ├── report/         # 确定性无建议交付报告生成器 (REPORT.md + JSON)
│   ├── adapter/        # 外部无头 Agent CLI 适配器
│   ├── loop/           # 外循环无人值守编排引擎 (go-kit/log 结构化日志)
│   ├── audit/          # 提示词与命令对冲审查引擎
│   └── mcp/            # stdio MCP Server
├── docs/               # SPEC.md 与 TEST_PLAN.md
├── AGENTS.md           # 本仓库开发与测试规范
└── Makefile            # vet / test / test-integration / test-fuzz
```

---

## License

本项目基于 [MIT License](LICENSE) 开源。
