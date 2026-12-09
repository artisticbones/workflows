# SPEC: looper (多语言 CLI + MCP 双模式闭环执行引擎)

## 1. 背景与目标 (Context & Goal)
- **解决的问题**：AI 编程在编码执行阶段容易出现偷改测试用例、上下文腐烂、提示词规则对冲、陷入同错死循环以及污染主工作区等问题；同时外部脚本模式与 IDE 对话模式割裂。
- **核心目标**：使用 Go 构建跨平台单二进制工具 `looper`，通过**硬约束下沉到代码层 + 软约束通过会话指令注入**的双层架构，支持 Go / Node / Python / Rust / Generic 多语言项目，同时提供 CLI 外循环与 stdio MCP Server 内循环。

## 2. 边界与约束 (Scope & Constraints)
- **核心架构原则**：
  - `cmd/` 仅作为 Cobra 参数解析薄壳；核心逻辑收敛在 `pkg/`。
  - 所有命令支持 `-C` / `--dir <target>`，严格作用于目标项目目录而非工具自身目录。
  - 硬约束（测试与 `.loop/SPEC.md` 防篡改、每轮门禁验证与熔断、Worktree 隔离）全部由代码层强制执行。
  - 软约束（不要向用户提问、沿用代码风格、最小改动、专注分配任务）通过共享常量 `config.SessionGuidelines` 注入会话，并支持加载用户自定义 `AGENTS.md`。
- **依赖约束**：`github.com/spf13/cobra`、`gopkg.in/yaml.v3`、`github.com/mark3labs/mcp-go`、`github.com/go-kit/log`、`github.com/stretchr/testify/require`。

## 3. 核心需求 (EARS)
- **REQ-01 (多语言初始化与自检)**：WHEN 执行 `looper init [--lang auto|go|node|python|rust|generic] [--agents <path>] [--force]`，THE SYSTEM SHALL 在目标目录生成 `.loop/config.yaml`、`.loop/SPEC.md` 和 `.loop/AGENTS.md`。WHEN 执行 `looper doctor [--json]`，THE SYSTEM SHALL 检查 `git`、Git 仓库状态、配置文件合法性及 `test_cmd` 可执行性并输出文本或 JSON 报告。
- **REQ-02 (防作弊回滚)**：WHEN `looper verify` 启动时，THE SYSTEM SHALL 检查未暂存与已暂存（`--cached`）差异；IF 命中 `gates.protected_regex`，THE SYSTEM SHALL 取消暂存并还原 `HEAD` 版本（若为新建暂存文件则删除），记录到 `violated_files`。
- **REQ-03 (多阶段门禁、循环打补丁回滚与交付报告)**：WHEN 执行 `looper verify --task <name> [--stage <stage>] [--json]`，THE SYSTEM SHALL 优先解析 `../wt-<task>`，按序推进 `gates.stages`（`unit`/`mock`/`smoke`/`e2e`，若未配置则回退单阶段 `test_cmd`），在首阶段带超时与进程树清理运行 `lint_cmd`，输出 `PASS` / `STAGE_PASSED` / `STAGE_ROLLED_BACK` / `RETRY` / `STOP_CIRCUIT_BREAKER` / `STOP_MAX_ROUNDS` 并落盘 `.loop/state/<task>/evidence.json`；当检测到循环打补丁（同错震荡、失败数退化、同文件原地打转）或超 `max_rounds` 时，回滚当前阶段至阶段入口提交 `EntryCommit`，并在流水线终止或全部通过时生成无建议纯事实 `.loop/state/<task>/REPORT.md`（亦可由 `looper report --task <name>` 按需生成）。
- **REQ-04 (MCP Server)**：WHEN 执行 `looper mcp [--dir <target>]`，THE SYSTEM SHALL 以 stdio 模式暴露 `loop_doctor`、`loop_verify`、`loop_report`、`loop_start`、`loop_cleanup` 与动态加载用户 `AGENTS.md` 的 `loop_workflow` Prompt。
- **REQ-05 (Worktree 沙箱与外循环)**：WHEN 执行 `looper start` / `run` / `cleanup`，THE SYSTEM SHALL 在 `../wt-<task>`（`loop/<task>` 分支）中执行，排除 `.loop/state` 的阶段 Checkpoint 提交，并由门禁引擎在触发循环打补丁或超轮次时回滚阶段入口并标记 `rolled_back=true`。
- **REQ-06 (提示词与命令对冲审查)**：WHEN 执行 `looper audit [--agent <name>] [--skills] [--agents] [--include-global-skills] [--prompt-only] [--json]`，THE SYSTEM SHALL 汇总 `SessionGuidelines`、`AGENTS.md`、`SKILL.md`、`SPEC.md` 与 `.loop/config.yaml` 并在空临时目录中通过配置项 `agents.audit_commands` 调用只读 Agent CLI 输出结构化 JSON 审查报告，存在 `HIGH` 风险时返回非 0 退出码。

## 4. 目录结构
```text
cmd/
├── looper/main.go      # 二进制入口 (looper)
└── *.go                # root, init, doctor, start, verify, run, report, cleanup, mcp, audit
pkg/
├── config/ # YAML 配置、LanguageSpec、SessionGuidelines
├── state/  # evidence.json 持久化与日志尾行截取
├── sandbox/# Git Worktree、历史追踪与 GuardProtected
├── gate/   # Runner、DoctorReport、VerifyTask、跨平台进程树清理
├── report/ # 确定性无建议交付报告 (REPORT.md)
├── adapter/# 外部无头 Agent CLI 适配器
├── loop/   # 外循环编排引擎 (go-kit/log)
├── audit/  # 提示词与命令对冲审查
└── mcp/    # stdio MCP Server
```
