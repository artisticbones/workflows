# Go Engineering & looper Conventions

## 1. 依赖与架构红线
- 坚持零重型外部依赖原则，优先使用 Go 标准库（`go/parser`、`go/ast`、`crypto/sha256`、`os/exec`、`sync/atomic` 等）。
- 禁止破坏 `cmd/` 下已有子命令的 Flag 名称与退出码语义。
- 涉及文件路径拼接一律使用 `filepath.Join`，严禁硬编码 `/` 或 `\`，确保 Windows 与 Linux 双平台兼容。

## 2. 错误处理与并发安全
- 严禁忽略错误（禁止 `_ = fn()`，除非显式注释说明忽略原因，如 `defer f.Close()`）。
- 向上透传错误时必须使用 `fmt.Errorf("context: %w", err)` 保留错误链；供上层判定的哨兵错误统一定义为包级 `var ErrXxx = errors.New(...)`。
- 文件持久化写入（如 `TASK_STATE.json`）必须采用“写同目录临时文件 + `os.Rename`”的原子写模式，禁止直接 `os.WriteFile` 覆盖目标文件。
- 所有并发共享状态必须通过 `-race` 检测，禁止在未加锁或未使用 `atomic` 的情况下跨 Goroutine 读写。

## 3. MCP 协议纯净性
- `pkg/mcp/` 及其调用链路中，**严禁**使用 `fmt.Print*` 向 `os.Stdout` 输出任何调试信息；所有日志必须写入 `os.Stderr` 或指定日志文件，防止破坏 JSON-RPC `stdio` 通信。

## 4. 测试与反作弊规范
- 单元测试优先采用 Table-Driven 风格，使用 `t.TempDir()` 隔离文件系统副作用，严禁污染仓库工作区。
- 严禁在测试代码中添加 `t.Skip()`、`t.SkipNow()` 来绕过失败用例。
- 严禁在业务代码中添加 `//nolint` 屏蔽静态检查，严禁在交付代码中残留 `panic("TODO")`。
- 涉及图调度、解析器、指纹归一化等核心逻辑，必须配套 `FuzzXxx(f *testing.F)` 模糊测试验证永不 panic 及核心不变量。