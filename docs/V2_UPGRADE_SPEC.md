# looper v2 架构升级规范

## 1. 升级目标
在保持 `looper` 零外部依赖 Go 单二进制的前提下，完成 4 项核心能力升级：
1. **门禁防作弊与 AST 契约锁定（`pkg/gate`）**：增加受保护文件 SHA-256 防篡改校验，以及基于 `go/ast` 的导出签名锁定与反作弊扫描。
2. **错误等价类熔断与状态协议（`pkg/loop`, `pkg/state`, `pkg/mcp`）**：实现报错日志去噪指纹熔断、原子状态落盘与跨阶段交接协议。
3. **离散数学化 DAG 并发调度（`pkg/dag`, `pkg/sandbox`, `cmd/`）**：解析 `BLUEPRINT.yaml`，实现 Kahn 拓扑排序与基于写集合不相交（Disjoint Write-Set）的多 `worktree` 并发调度。
4. **轨迹落盘与对比蒸馏（`pkg/audit`, `pkg/report`）**：记录带 0/1/-1 奖励标签的 JSONL 轨迹，并支持生成防坑规则摘要。

## 2. 红线约束（严禁违反）
- **向后兼容**：不得破坏 `cmd/` 下现有子命令（`init`、`verify`、`doctor`、`cleanup`、`mcp`、`run`、`start`）的既有参数与退出码语义。
- **MCP 协议纯净**：`pkg/mcp` 运行期间严禁向 `os.Stdout` 输出任何非 JSON-RPC 日志（调试信息必须走 `os.Stderr`）。
- **零重型依赖**：优先使用 Go 标准库（`go/parser`、`go/ast`、`crypto/sha256` 等），禁止引入数据库、消息队列等外部重依赖。
- **双平台编译**：必须保持 Windows (`proc_windows.go`) 与 Linux/Unix (`proc_unix.go`) 均可正常编译。

## 3. 核心系统不变量（测试必须断言）
- **I1（门禁不可篡改）**：受保护文件被修改后，门禁必须判定失败并自动通过 `git checkout -- <file>` 还原。
- **I2（零并发写冲突）**：DAG 调度器并发运行任意两个节点 $u, v$ 时，其声明的写集合必满足 $W(u) \cap W(v) = \emptyset$（含目录前缀重叠检测）；若图含环，必须显式返回 `ErrCycleDetected`。
- **I3（状态原子落盘）**：`pkg/state` 写入状态文件必须采用“写临时文件 + `os.Rename`”原子替换，禁止产生半截 JSON。

## 4. 分阶段施工清单

### Phase 1：`pkg/gate` 防篡改与 AST 反作弊
- 新增 `pkg/gate/tamper.go`：受保护文件 SHA-256 基线计算、执行前验签与自动还原。
- 新增 `pkg/gate/astcheck.go`：基于 `go/parser` + `go/ast` 实现导出 `interface`/函数签名基线对比，并拦截残留 `panic("TODO")`、`t.Skip()`、`t.SkipNow()` 及新增 `//nolint`。
- 修改 `pkg/gate/runner.go` 与 `pkg/gate/service.go`：在执行测试命令前串联 `tamper` 与 `astcheck`。
- 新增单测：`pkg/gate/tamper_test.go`、`pkg/gate/astcheck_test.go`。

### Phase 2：`pkg/loop`、`pkg/state`、`pkg/mcp` 熔断与状态升级
- 新增 `pkg/loop/breaker.go`：剥离时间戳、内存地址、耗时后计算 SHA-256 前 8 字节错误指纹；连续 3 次同指纹报错或连续 2 次门禁篡改触发 `CIRCUIT_TRIPPED`。
- 修改 `pkg/state/store.go`：扩展状态结构（`ProtectedHashes`、`BreakerState`、`CurrentPhase`）并确保原子落盘。
- 修改 `pkg/loop/engine.go` 与 `pkg/mcp/server.go`：接入熔断器，并在 MCP 返回结果中暴露熔断状态与阶段切换提示。
- 新增测试：`pkg/loop/breaker_test.go`、`pkg/loop/breaker_fuzz_test.go`（验证指纹函数永不 panic）。

### Phase 3：`pkg/dag` 离散数学化蓝图调度器
- 新增 `pkg/dag/blueprint.go`：解析 `BLUEPRINT.yaml`（`id`、`depends_on`、`write_set`、`gate_cmd`）。
- 新增 `pkg/dag/scheduler.go`：Kahn 拓扑排序 + 环检测 + 写集合互斥判定 + 基于 `pkg/sandbox/worktree.go` 的并发执行与自动合入。
- 修改 `cmd/run.go` 或 `cmd/start.go`：增加 `--blueprint <path>` 参数入口。
- 新增测试：`pkg/dag/scheduler_test.go`、`pkg/dag/scheduler_fuzz_test.go`（随机图验证环检测、拓扑序与写集合互斥不变量）。

### Phase 4：`pkg/audit` 与 `pkg/report` 轨迹落盘与蒸馏
- 修改 `pkg/audit/collect.go`：每次门禁运行后追加 JSONL 轨迹（`task_id`、`phase`、`error_sig`、`reward` [1.0/0.0/-1.0]、`diff_stat`）。
- 修改 `pkg/report/report.go`：支持从失败→成功轨迹对中提取防坑规则 Markdown 摘要。
- 补齐对应单元测试并通过全仓库回归。