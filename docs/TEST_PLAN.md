# 测试用例规格书 (Test Plan) - looper

## 0. 测试约定（对齐 `AGENTS.md`）
* **测试框架**：Go `testing` + `github.com/stretchr/testify/require`
* **编码风格**：表驱动测试（Table-Driven Tests），核心用例含 `AC-xx` 编号
* **隔离边界**：文件与 Git 操作统一在 `t.TempDir()` 中执行（Windows 下在 `t.Cleanup` 清理 `.git/objects` 只读权限）

## 1. 验收用例矩阵

| 用例 ID | 目标包 | 场景描述 | 预期断言 |
| :--- | :--- | :--- | :--- |
| `AC-01` | `pkg/config` | 默认初始化与 YAML 解析 | 幂等生成 3 文件，`MaxRounds == 5`，含受保护正则 |
| `AC-02` | `pkg/sandbox` | 防作弊回滚（未暂存 / 暂存 `.loop/SPEC.md` / 新建暂存文件） | 全部还原或删除，工作区干净 |
| `AC-03` | `pkg/gate` | 门禁全绿判定 | `Passed == true`、`Decision == PASS`、`evidence.json` 落盘 |
| `AC-04` | `pkg/gate` | 同错 Hash 熔断 | 第 1 轮 `RETRY`，第 2 轮 `STOP_CIRCUIT_BREAKER` |
| `AC-05` | `pkg/gate` | 最大轮次熔断 | 第 2 轮达到上限返回 `STOP_MAX_ROUNDS` |
| `AC-06` | `pkg/gate` | 命令超时进程树中止 | 约 1s 内中止并返回含 `command timed out` 的非 `PASS` 结果 |
| `AC-07` | `pkg/sandbox` | Worktree 创建与清理 | 创建 `../wt-<task>` 与 `loop/<task>`，清理后均不存在 |
| `AC-08` | `pkg/mcp` | MCP Tools 与 Prompt 注册 | 包含 `loop_doctor`、`loop_verify`、`loop_report`、`loop_start`、`loop_cleanup`、`loop_workflow` |
| `AC-09`–`AC-10` | `pkg/config` | 多语言探测、自定义 `agent.md` 与最小配置隔离 | 正确探测 Python/Node，不泄漏 Go 默认值 |
| `AC-11`–`AC-15` | `pkg/audit` | 资产聚合去重、JSON 审查结果提取、空临时目录隔离执行与 `HasHighRisk` 强制阻断 | 正确收集并去重资产、拒绝非法目录/缺失技能路径、在含噪声输出中稳定提取裁决 JSON、隔离目录不污染目标仓库 |
| `AC-16` | `pkg/gate` | 多阶段流水线推进与循环打补丁回滚 | 阶段通过推进 `STAGE_PASSED`、非阻断阶段循环打补丁回滚 `STAGE_ROLLED_BACK` 并继续后续阶段 |
| `AC-17` | `pkg/report` | 确定性无建议交付报告 (`REPORT.md`) | 计算阶段完成率、标注历史代码关联且不包含修复建议 |

## 2. 验证命令
```bash
go vet ./...
go test -v -count=1 ./pkg/...
```
