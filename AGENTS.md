# Project Agent Guidelines

1. **核心红线**：在修复代码阶段，严禁修改任何 `*_test.go`、`test/` 目录下的测试代码与断言，或 `.loop/SPEC.md`，只能修改业务实现代码。
2. **零打断原则**：不要向用户提问确认，遇到歧义按仓库现有约定与最小改动原则直接决策。
3. **单测规范**：优先使用表驱动测试（Table-Driven Tests），外部依赖通过 Interface + Mock 隔离。
4. **验证方式**：每次修改后使用 `looper verify`（或 `make test-gate`）验证，严禁绕过门禁直接宣称完成。
