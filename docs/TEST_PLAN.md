# 测试用例规格书 (Test Plan) - looper

> **给 Test Agent 的指令**：严格按照本文件中的目标路径、Build Tag、输入与断言生成表驱动单元测试与集成测试，不得遗漏边界用例，不得弱化断言。

## 0. 全局环境与代码约定
* **目标模块**：`looper`（CLI + MCP 双模式闭环执行引擎）
* **测试框架**：Go `testing`（表驱动测试 Table-Driven Tests + `t.TempDir()` 隔离）
* **隔离标签 (Build Tags)**：集成测试 `//go:build integration`、E2E `//go:build e2e`、冒烟 `//go:build smoke`

## 1. 单元测试 (Unit Tests)
* **编码风格**：强制使用表驱动测试（Table-Driven Tests），用例名包含 `AC-xx` 编号
* **Mock / 隔离边界**：文件与 Git 操作统一在 `t.TempDir()` 临时目录中执行，禁止污染宿主仓库

| 用例 ID | 目标包 | 场景描述 | 前置条件 (Given) | 触发动作 (When) | 预期输出 / 断言 (Then) |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `AC-01` | `internal/config` | 配置默认生成与解析 | 空临时目录 | 调用 `InitDefault()` 并 `Load()` | 生成合法 YAML，`CircuitBreaker.MaxRounds == 5` 且包含默认 `ProtectedRegex` |
| `AC-02` | `internal/sandbox` | 防作弊强制回滚 | 临时 Git 仓库中 `foo_test.go` 被修改 | 调用 `GuardProtected()` | 返回 `["foo_test.go"]`，且 `git status` 显示该文件已恢复未修改 |
| `AC-03` | `internal/gate` | 门禁全绿判定 | `test_cmd` 返回退出码 0 | 调用 `Verify()` | `Passed == true`，`Decision == "PASS"`，证据写入 `evidence.json` |
| `AC-04` | `internal/gate` | 同错 Hash 熔断 | 第 1、2 轮 `test_cmd` 输出完全相同的错误 | 连续调用两次 `Verify()` | 第 1 轮返回 `RETRY`，第 2 轮返回 `STOP_CIRCUIT_BREAKER` |
| `AC-05` | `internal/gate` | 最大轮次熔断 | `max_rounds=2`，每轮报错内容不同 | 连续调用 2 次 `Verify()` | 第 2 轮返回 `STOP_MAX_ROUNDS` |
| `AC-06` | `internal/gate` | 命令超时控制 | `timeout_sec=1`，`test_cmd` 休眠 5 秒 | 调用 `Verify()` | 在约 1~2 秒内中止并返回非 `PASS` 结果，不无限挂起 |
| `AC-07` | `internal/sandbox` | Worktree 创建与清理 | 临时 Git 仓库 | 依次调用 `Create()` 和 `Cleanup(force=true)` | 创建独立目录与 `loop/<task>` 分支；清理后目录与分支均不存在 |
| `AC-08` | `internal/mcp` | MCP Server 工具注册 | 初始化 `mcp.NewServer()` | 检查已注册 Tools 与 Prompts | 包含 `loop_doctor`、`loop_verify`、`loop_start`、`loop_cleanup` 及 `loop_workflow` |

## 2. 集成 / E2E / 冒烟测试
* `make test-gate`：执行 `go vet ./...` 与全量表驱动单元测试
* `make build`：编译 `looper` 二进制并执行 `./looper doctor` 自检
