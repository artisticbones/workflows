# Looper v1 vs v2 使用指南与能力跃迁手册

> **架构演进说明**：单任务线性闭环（原 `pkg/loop`）已与 DAG 并发调度（`pkg/dag`）合并为**统一 Blueprint 执行引擎**。现有单任务命令（`looper run <task>` / `start` / `verify` / `report` / `cleanup`）与 MCP 5 个工具保持兼容（单任务在内部隐式转换为 `merge_policy: manual`、`verify_first: true` 的单节点 Blueprint）；多节点与全生命周期管理请使用 `looper blueprint {init,validate,plan,run,status,resume,cleanup}`。

这份文档回答四个核心问题：
1. **一期（v1）和二期（v2）各自怎么用？**
2. **怎么证明程序真的变得更强壮了？**
3. **怎么亲手做实验，直观体会 v1 与 v2 的差异？**
4. **这些差异在真实研发中到底能用来干什么？**

```mermaid
flowchart LR
    subgraph V1["Looper v1：单任务线性闭环"]
        A1["looper init / start"] --> A2["单 Worktree 串行开发"]
        A2 --> A3["git diff 正则守卫 + 多阶段测试"]
        A3 --> A4["原始哈希/计数回滚"]
        A4 --> A5["客观 REPORT.md"]
    end

    subgraph V2["Looper v2：可信门禁 + 语义熔断 + 并发调度 + 经验蒸馏"]
        B1["looper run / --blueprint"] --> B2["多 Worktree 写集合互斥并发 (I2)"]
        B2 --> B3["SHA-256 防篡改 (I1) + Go AST 反作弊"]
        B3 --> B4["去噪指纹熔断 CIRCUIT_TRIPPED + 原子状态 (I3)"]
        B4 --> B5["JSONL 奖励轨迹 + 防坑规则蒸馏 REPORT.md"]
    end

    V1 -->|"架构升级（零新增外部依赖）"| V2
```

---

## 一、一期（v1）与二期（v2）各自怎么用

> **向后兼容**：v2 对 v1 100% 向后兼容。所有一期命令、参数与退出码保持不变；沿用一期命令即可自动获得防篡改、AST 反作弊、原子落盘、去噪熔断与轨迹蒸馏能力，同时解锁 DAG 并发调度等新入口。

### 1. 一期（v1）使用方法：单任务串行闭环

适用场景：**单个需求 / 单个重构任务，一个 Worktree 内按阶段顺序推进（`unit` → `mock` → `smoke` → `e2e`）。**

#### 方式 A：CLI 外循环挂机（无人值守）
```bash
# 1. 初始化配置与前置文档模板
looper init --lang go

# 2. 准备非空前置文档（.loop/SPEC.md、.loop/DESIGN.md、.loop/TEST_PLAN.md）并提交
git add -A && git commit -m "docs: add spec, design, and test plan"

# 3. 体检 + 对冲审查（可选，防 Prompt/命令互相打架）
looper doctor --json
looper audit --dir . --agent codex

# 4. 启动单任务闭环（创建 .loop/worktrees/<task>，循环：验证 -> Agent 修复 -> 验证）
looper run feat-order --agent codex

# 5. 查看客观交付报告并合入清理
looper report --task feat-order
looper cleanup feat-order --merge
```

#### 方式 B：MCP 内循环（Cursor / Claude Code / Codex 对话开发）
1. 在客户端注册 `looper mcp`（支持按请求传 `project_dir`，或 `looper mcp --dir <仓库>` 固定单项目）。
2. 调用 Prompt `loop_workflow` 注入零打断规则与项目 `AGENTS.md`。
3. 依次调用：`loop_start(task_name)` → 修改代码 → `loop_verify(task_name)` → 通过/停止后调 `loop_report(task_name)` → `loop_cleanup(task_name, merge=true)`。

---

### 2. 二期（v2）使用方法：可信硬门禁 + DAG 多任务并发 + 轨迹蒸馏

二期在保留全部 v1 用法的同时，新增了 **3 种高频用法**：

#### 用法 1：沿用 `looper run <task>` / MCP `loop_verify`，自动启用 v2 强护栏
无需改动命令，v2 在底层自动新增以下运行态文件（位于 `<worktree>/.loop/state/<task>/`）：
- `protected_hashes.json`：受保护文件 SHA-256 基线；
- `ast_signatures.json`：导出接口/函数/方法 AST 签名基线；
- `evidence.json`：原子替换写入，新增 `current_phase`、`verified_commit`、`breaker_state`；
- `trajectory.jsonl`：每轮门禁的奖励轨迹（`1.0` / `0.0` / `-1.0`）；
- `REPORT.md`：在原有“完成情况 + 人工决策项（零建议方案）”基础上，自动追加 **“3. 防坑规则摘要（失败→成功对比蒸馏）”**。

MCP `loop_verify` 的返回 JSON 也会自动多出四个关键控制字段，供对话中的 Agent 严格按状态机交接：
```json
{
  "decision": "STOP_CIRCUIT_BREAKER",
  "current_phase": "unit",
  "phase_transition": "HALT_PHASE: unit (CIRCUIT_TRIPPED); stop retrying and call loop_report",
  "circuit_status": "CIRCUIT_TRIPPED",
  "breaker_state": {
    "status": "CIRCUIT_TRIPPED",
    "tripped": true,
    "last_error_fingerprint": "a1b2c3d4e5f60708",
    "consecutive_same_error": 3,
    "consecutive_tamper_count": 0
  }
}
```

#### 用法 2：用 `BLUEPRINT.yaml` 并发调度多模块 DAG（v2 独占）
当你有一个可拆成多个子模块的大任务时，编写蓝图文件（参考 [examples/BLUEPRINT.yaml](../examples/BLUEPRINT.yaml)）：

```yaml
version: "1"
name: "rate-limiter-module"
# base_branch: "main"  # 可选，必须与当前集成分支一致
max_concurrency: 3

nodes:
  - id: "N1_REDIS_STORE"
    depends_on: []
    write_set: ["pkg/store/redis/"]
    gate_cmd: "go test -race -v ./pkg/store/redis/..."

  - id: "N2_RULE_PARSER"
    depends_on: []
    write_set: ["pkg/rule/"]
    gate_cmd: "go test -race -v ./pkg/rule/..."

  # 与 N2 写集合前缀重叠：即使没写 depends_on，调度器也会强制串行
  - id: "N3_RULE_VALIDATOR"
    depends_on: []
    write_set: ["pkg/rule/validator.go", "pkg/rule/validator_test.go"]
    gate_cmd: "go test -race -v ./pkg/rule/..."

  # 依赖 N1 和 N2：两者通过并自动合入后才解锁
  - id: "N4_LIMITER_CORE"
    depends_on: ["N1_REDIS_STORE", "N2_RULE_PARSER"]
    write_set: ["pkg/limiter/"]
    gate_cmd: "go test -race -fuzz=FuzzAllow -fuzztime=5s ./pkg/limiter/..."
```

一条命令并发执行并自动合入：
```bash
looper run --blueprint examples/BLUEPRINT.yaml
```

#### 用法 3：使用 v2 一键全量工程验收（[Makefile](../Makefile)）
```bash
make vet          # 静态检查
make test-race    # 开启 CGO/GCC 的全仓库竞态检测
make fuzz         # 自动运行 FuzzNormalize 与 FuzzDAG 模糊测试
make cross-build  # Windows + Linux 双平台交叉编译校验
make verify-all   # 一键跑完以上全部门禁
```

> **Windows 提示**：若本机使用较新版 MinGW-w64/GCC 直接执行 `go test -race` 触发 `ThreadSanitizer failed to allocate ... (error code: 87)`，可通过 `make test-race`（已按 Windows 自动附加兼容参数）或显式传参运行：
> ```powershell
> go test -race -count=1 -ldflags="-extldflags=-Wl,--disable-high-entropy-va,--disable-dynamicbase" ./...
> ```

---

## 二、怎么知道程序真的变得更强壮了？

“强壮”不是凭感觉说的，v2 把它落成了 **4 组可量化、可复现的工程证据**：

| 强壮性维度 | v1 的薄弱点 | v2 的硬性保障（不变量） | 可直接运行的验证证据 |
| :--- | :--- | :--- | :--- |
| **1. 防作弊可信度** | 只靠 `git diff` 守受保护文件；Agent 改函数签名、加 `t.Skip()`、`//nolint`、`panic("TODO")` 门禁可能放行 | **不变量 I1**：SHA-256 哈希验签 + 自动 `git checkout` 还原；Go AST 导出签名基线锁定 + 反作弊扫描 | `go test -race -v ./pkg/gate/...`（`TestTamper_*`、`TestASTCheck_*`） |
| **2. 死循环识别精度** | 依赖原始报错文本，时间戳/内存地址/耗时变化会骗过“相同报错”检测 | 去噪指纹（剥离时间戳、`0x...` 地址、耗时）+ 连续 3 次同指纹或连续 2 次篡改触发 `CIRCUIT_TRIPPED` | `go test -fuzz=FuzzNormalize -fuzztime=5s ./pkg/loop/...`（13 万+ 随机噪声用例 0 panic、幂等） |
| **3. 并发安全性** | 不支持多任务并发；若人工并行易出现 git 冲突与竞态 | **不变量 I2**：Kahn 环检测（`ErrCycleDetected`）+ 写集合两两不相交 $W(u) \cap W(v) = \emptyset$（含目录前缀） | `go test -fuzz=FuzzDAG -fuzztime=5s ./pkg/dag/...`（12 万+ 随机有向图，独立 DFS 交叉验证 0 冲突） |
| **4. 崩溃恢复与协议稳定** | `os.WriteFile` 非原子覆盖，断电/强杀易留半截 JSON；MCP stdout 无测试守门 | **不变量 I3**：临时文件 + `Sync` + `os.Rename` 原子替换；MCP 单测劫持 `os.Stdout` 断言输出为 0 字节 | `go test -race -v ./pkg/state/... ./pkg/mcp/...` |

全部 11 个包均通过 `go test -race -count=1 ./...` 零数据竞争检测，且 `go.mod` **零新增外部依赖**——强壮性提升没有以引入数据库、消息队列或脆弱第三方库为代价。

---

## 三、怎么亲手体会到 v1 和 v2 的差异？（5 个动手实验）

你可以直接在当前仓库里做这 5 个 1 分钟小实验，肉眼就能看到差异：

### 实验 1：体会“防作弊门禁”——假装 Agent 偷懒作弊
1. **场景**：在任务 worktree 里把某个失败的测试改成 `t.Skip("later")`，或者在业务代码里留下 `panic("TODO")`，或者删掉一个已导出的接口方法，或者偷偷改掉 `.loop/SPEC.md` 里的验收标准。
2. **v1 的表现**：只要 `go test` 退出码是 0（比如 `t.Skip()` 跳过失败测试），v1 会直接判 `PASS` 放行。
3. **v2 的表现**：
   - 改 `.loop/SPEC.md` / `*_test.go` → [pkg/gate/tamper.go](../pkg/gate/tamper.go) 发现 SHA-256 不匹配，**不等测试命令跑完直接判失败，并把文件自动还原回基线版本**；
   - 加 `t.Skip()` / `panic("TODO")` / `//nolint` / 破坏导出签名 → [pkg/gate/astcheck.go](../pkg/gate/astcheck.go) 在测试前直接拦截并报出精确文件与行号。
4. **快速体验命令**：
   ```bash
   go test -race -v -run "TestGateRunner_FailsAndRestoresOnTamperedProtectedFile|TestGateRunner_BlocksOnASTAntiCheatViolation" ./pkg/gate/...
   ```

### 实验 2：体会“去噪错误指纹熔断”——带时间戳的死循环
1. **场景**：测试每次失败输出完全相同的逻辑错误，但每轮带有不同的时间戳、指针地址和耗时：
   - 第 1 轮：`2026-12-17T10:00:01Z FAIL TestOrder (0.01s) 0xc00001`
   - 第 2 轮：`2026-12-17T10:00:02Z FAIL TestOrder (0.02s) 0xc00002`
   - 第 3 轮：`2026-12-17T10:00:03Z FAIL TestOrder (0.03s) 0xc00003`
2. **v1 的表现**：原始文本每轮都不一样，会误以为“报错变了，还在推进”，白白烧掉所有 `max_rounds` 与 Token。
3. 关闭普通任务可选的提前回滚规则后，[pkg/gate/breaker.go](../pkg/gate/breaker.go) 会将这三条日志归为同一指纹，在第三轮触发 `CIRCUIT_TRIPPED`。
4. **快速体验命令**：
   ```bash
   go test -race -v -run "TestErrorFingerprint_IgnoresVolatileNoise|TestRun_TripsCircuitBreakerOnThreeIdenticalErrorFingerprints" ./pkg/loop/...
   ```

### 实验 3：体会“DAG 智能并发与自动防冲突”
1. **场景**：查看 [examples/BLUEPRINT.yaml](../examples/BLUEPRINT.yaml) 的 4 个节点：
   - `N1_REDIS_STORE` 写 `pkg/store/redis/`
   - `N2_RULE_PARSER` 写 `pkg/rule/`
   - `N3_RULE_VALIDATOR` 写 `pkg/rule/validator.go`（与 N2 目录前缀重叠，但**故意没写** `depends_on: [N2_RULE_PARSER]`）
   - `N4_LIMITER_CORE` 依赖 `N1` 和 `N2`
2. **v1 的表现**：只能串行一个个做，或者靠人肉拆 4 个分支自己解决 merge conflict。
3. **v2 的表现**：`N1` 和 `N2` 自动并发拉起 2 个独立 worktree 同时跑；`N3` 被调度器自动识别出与 `N2` 写集合重叠而延迟等待，直到 `N2` 结束合入后才启动；`N4` 自动等 `N1`、`N2` 都合入后再运行。
4. **快速体验命令**：
   ```bash
   go test -race -v -run "TestScheduler_DisjointConcurrencyAndPrefixSerialization|TestScheduler_WorktreeExecutionAndAutoMerge" ./pkg/dag/...
   ```

### 实验 4：体会“失败 → 成功对比蒸馏”
1. **场景**：一个任务在 `unit` 阶段第 1 轮失败（`reward: 0.0` 或篡改 `-1.0`），第 2 轮改了正确文件后通过（`reward: 1.0`）。
2. **v1 的表现**：`REPORT.md` 只告诉你“完成度 100%，所有阶段通过”，过程里踩过的坑彻底丢失。
3. **v2 的表现**：`.loop/state/<task>/trajectory.jsonl` 完整记录了每轮奖励与改动面，`REPORT.md` 自动新增 **“## 3. 防坑规则摘要（失败→成功对比蒸馏）”**，把“哪类报错指纹 + 怎么改才过关”沉淀下来。
4. **快速体验命令**：
   ```bash
   go test -race -v -run "TestGenerate_IncludesDistilledPitfallsFromTrajectory" ./pkg/report/...
   ```

### 实验 5：体会“MCP 协议纯净性与状态交接”
1. **场景**：IDE/Agent 客户端通过 `stdio` 调 `loop_verify`。
2. **v1 的表现**：只拿到 `decision`，不清楚当前熔断计数、错误指纹，也容易因意外 stdout 输出污染 JSON-RPC 流。
3. **v2 的表现**：直接返回 `circuit_status`、`breaker_state`、`phase_transition`，且单测实证 `os.Stdout` 零脏输出。
4. **快速体验命令**：
   ```bash
   go test -race -v -run "TestLoopVerify_ExposesBreakerStateAndKeepsStdoutClean" ./pkg/mcp/...
   ```

---

## 四、这种差异在真实研发中能用来干什么？

| 升级能力 | 解决的真实研发痛点 | 能直接落地的业务场景 |
| :--- | :--- | :--- |
| **SHA-256 防篡改 + AST 反作弊** | AI 写代码最常见的“糊弄式过关”：改弱单测、删接口参数、加 `t.Skip`、`//nolint`、`panic("TODO")` | **核心模块/公共 SDK 托管研发**：把接口契约与测试先写好，放心把实现交给 Codex/Claude 过夜跑，早上起来只要 `PASS`，就能确信不是“删测试换来的绿灯” |
| **去噪指纹熔断（`CIRCUIT_TRIPPED`）** | 挂机跑大任务时，Agent 反复在同一个环境/逻辑错误上打转，一晚上烧光几十美元 Token | **无人值守夜间挂机（自动化流水线）**：精准识别等价死循环，第 3 轮果断熔断并保留现场，省下大量 Token 与排查时间 |
| **原子状态落盘 + MCP 阶段交接** | 多 Agent 切换、电脑休眠/进程被杀导致状态文件损坏；对话式 Agent 不知道何时该停、何时该切阶段 | **人机混合长周期任务**：CLI 跑一半暂停，切到 Cursor/Codex MCP 继续接管，状态绝不损坏，Agent 按 `phase_transition` 严格推进或止损 |
| **写集合不相交 DAG 并发调度** | 大需求动辄改 5–10 个包，单 Agent 串行太慢、上下文爆炸；直接开多个 Agent 并发又疯狂 Git 冲突 | **中大型特性拆解并行交付**：先用规划/设计阶段产出 `BLUEPRINT.yaml`（把模块按目录划清 `write_set`），用 `looper run --blueprint` 一键并发拉起多 Worktree 跑门禁并自动合入 |
| **奖励轨迹 JSONL + 防坑规则蒸馏** | 团队用 AI 踩过的坑每次新会话都会重踩一遍，经验无法沉淀成项目资产 | **团队 AI 经验库与 `AGENTS.md` 迭代**：定期收集 `trajectory.jsonl` 与蒸馏出的防坑规则摘要，把高频踩坑点反向沉淀进项目 `AGENTS.md` 或自定义 Skill，让 AI 越用越懂你的代码库 |

---

## 五、日常使用速查建议

- **小功能 / 单模块修复 / 日常对话开发**：用 `looper mcp`（`loop_start` → 改代码 → `loop_verify` → `loop_report` → `loop_cleanup`）或 `looper run <task>`，无感享受 v2 的防篡改、AST 反作弊、去噪熔断与防坑蒸馏。
- **跨多包的大需求 / 重构**：先按目录划分 `write_set` 写出 `BLUEPRINT.yaml`，用 `looper run --blueprint BLUEPRINT.yaml` 让调度器自动并发与防冲突合入。
- **既有测试契约演进**（如接口从占位 `501` 升级为鉴权 `401`）：受不变量 I1 约束，不在任务工作树内放开修改白名单；请先在基线分支人工更新并提交相关测试与 `SPEC.md`，再启动 `loop_start` / `looper run`。
- **合并代码前**：运行 `make verify-all` 跑通 `vet` + `-race` + `fuzz` + 双平台编译。
