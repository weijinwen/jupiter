# Worker 命令执行模块

本文档介绍 Jupiter 框架的 Worker 模块，既支持一次性命令行任务，也支持常驻内存的 cron 定时调度。

## 概述

Worker 模块采用**命令模式（Command Pattern）**设计，允许开发者注册可执行的命令，并通过命令行参数触发执行。主要用于数据迁移、定时任务、数据清理等一次性任务场景；此外，注册的命令还可以通过 `[jupiter.cron.worker]` 配置在应用进程内常驻调度（见[常驻内存调度](#常驻内存调度)）。

## 核心概念

### Command 接口

```go
type Command interface {
    Name() string                    // 命令名称
    Run(ctx context.Context) error   // 执行命令
}
```

### 命令注册表

Worker 使用全局注册表管理命令，支持线程安全的注册和获取。

## 使用方法

### 1. 注册函数命令

```go
package main

import (
    "context"
    "fmt"

    "github.com/weijinwen/jupiter"
    "github.com/weijinwen/jupiter/pkg/worker"
)

func main() {
    app, err := jupiter.New()
    if err != nil {
        panic(err)
    }

    // 注册命令
    worker.RegisterFunc("send-email", func(ctx context.Context) error {
        fmt.Println("发送邮件...")
        // 执行邮件发送逻辑
        return nil
    })

    if err := app.Run(); err != nil {
        panic(err)
    }
}
```

### 2. 实现自定义命令

```go
type DataSyncCommand struct {
    sourceDB *gorm.DB
    targetDB *gorm.DB
}

func (c *DataSyncCommand) Name() string {
    return "data-sync"
}

func (c *DataSyncCommand) Run(ctx context.Context) error {
    // 执行数据同步
    return c.syncData(ctx)
}

// 注册
worker.Register(&DataSyncCommand{
    sourceDB: db1,
    targetDB: db2,
})
```

### 3. 命令行执行

支持子命令入口，同时兼容旧版 `--cmd=`：

```bash
# 启动服务（不执行命令）
go run main.go --config=config.toml serve

# 执行指定任务（对应 worker 命令名）
go run main.go --config=config.toml run send-email

# 数据库迁移（pkg/store/gorm 内置命令）
go run main.go --config=config.toml migration:run
go run main.go --config=config.toml migration:status

# 兼容旧写法
go run main.go --config=config.toml --cmd=send-email

# 指定超时时间
go run main.go --config=config.toml run send-email --cmd-timeout=5m

# 支持的格式：ns, us, ms, s, m, h
go run main.go --config=config.toml run send-email --cmd-timeout=300s
```

子命令解析规则：

- 命令行第一个位置参数视为子命令，其余位置参数均为子命令参数，可与 flag 交错书写。
- `serve`：忽略命令执行，正常启动应用（等价于不传子命令）。
- `run <task>`：执行名为 `<task>` 的 worker 命令；缺少任务名时报错退出。
- 其他子命令（如 `migration:run`、`migration:status`）：直接作为 worker 命令名执行。
- 子命令优先于 `--cmd`；未传子命令时沿用 `--cmd`。
- 子命令可以写在 flag 之前或之后（如 `./app migration:run --config=config.toml` 与 `./app --config=config.toml migration:run` 等价）。

说明：命令执行钩子注册在 `conf.OnLoaded` 回调中，因此需要通过 `--config=...` 触发配置加载（或手动调用 `conf.LoadFromReader`/`conf.LoadFromDataSource` 触发 `OnLoaded`），否则只传 `--cmd` 不会执行命令。

## 增强功能

### 超时控制

使用 `WithTimeout` 包装命令：

```go
cmd := &DataSyncCommand{}
timeoutCmd := worker.WithTimeout(cmd, 10*time.Minute)
worker.Register(timeoutCmd)
```

### 命令链

多个命令按顺序执行：

```go
// 创建多个命令
cmd1 := worker.CommandFunc(func(ctx context.Context) error {
    fmt.Println("步骤1: 备份数据")
    return nil
})

cmd2 := worker.CommandFunc(func(ctx context.Context) error {
    fmt.Println("步骤2: 执行迁移")
    return nil
})

cmd3 := worker.CommandFunc(func(ctx context.Context) error {
    fmt.Println("步骤3: 验证结果")
    return nil
})

// 创建命令链
chain := worker.Chain(cmd1, cmd2, cmd3)
worker.Register(chain)
```

执行命令链：
```bash
go run main.go --config=config.toml --cmd=chain
```

### 可中断的命令链

使用 `ChainWithStop` 创建可在中途停止的链：

```go
chain := worker.ChainWithStop(
    worker.CommandFunc(step1),
    worker.CommandFunc(step2),
    worker.CommandFunc(step3),
)
worker.Register(chain)
```

在命令中返回 `worker.ErrStopChain` 可提前终止链式执行（不报错）：

```go
func step2(ctx context.Context) error {
    // 检查是否需要停止
    if shouldStop() {
        return worker.ErrStopChain  // 正常停止，不报错
    }
    return nil
}
```

注意：`ChainWithStop` 创建的命令名称为 `chain-with-stop`（普通 `Chain` 为 `chain`），命令行执行时使用 `--cmd=chain-with-stop`。`ErrStopChain` 仅被 `ChainWithStop` 识别为正常停止，普通 `Chain` 会将其当作普通错误返回。

### 命令列表与手动执行

```go
// 列出所有已注册命令（无序）
names := worker.List()

// 手动执行指定命令（返回 error，找不到命令时返回 command not found: <name>）
err := worker.Execute(context.Background(), "send-email")
```

`worker.CommandFunc` 的 `Name()` 固定返回 `"anonymous"`（直接 `worker.Register(cmdFunc)` 时以该名称注册/覆盖）；包装 `worker.WithTimeout(cmd, timeout)` 不改变内部命令的名称。

## 配置选项

### 命令行参数

| 参数 | 说明 | 默认值 |
|------|------|--------|
| `--cmd` | 要执行的命令名称（兼容旧写法，子命令优先） | 空字符串（不指定时不执行命令） |
| `--cmd-timeout` | 命令执行超时时间 | 30m |

### 示例配置

```toml
# config.toml 中不需要特殊配置
# 通过命令行参数控制
```

## 典型应用场景

### 1. 数据迁移

```go
func main() {
    app, err := jupiter.New()
    if err != nil {
        panic(err)
    }

    app.RegisterWorker("migrate-users", func(ctx context.Context) error {
        // 从旧表迁移用户数据到新表
        return migrateUsers(ctx)
    })

    app.Run()
}
```

### 2. 定时任务

注册清理任务与报表任务后，既可以用外部 crontab 触发一次性命令，也可以开启常驻内存调度：

```go
func main() {
    app, err := jupiter.New()
    if err != nil {
        panic(err)
    }

    // 注册清理任务
    app.RegisterWorker("cleanup-logs", func(ctx context.Context) error {
        // 清理7天前的日志
        cutoff := time.Now().AddDate(0, 0, -7)
        return deleteOldLogs(ctx, cutoff)
    })

    // 注册报表生成任务
    app.RegisterWorker("generate-report", func(ctx context.Context) error {
        return generateDailyReport(ctx)
    })

    app.Run()
}
```

方式一：外部 crontab 调用一次性命令
```bash
# 添加到 crontab
0 2 * * * cd /app && ./myapp --config=config.toml --cmd=cleanup-logs
0 6 * * * cd /app && ./myapp --config=config.toml --cmd=generate-report
```

方式二：常驻内存调度（见下节）。代码里用 `worker.RegisterResident` 标注常驻任务与默认表达式：

```go
worker.RegisterResident(&CleanupLogsCommand{}, "0 2 * * *")
worker.RegisterResident(&GenerateReportCommand{}, "0 6 * * *")
```

然后在 `config.toml` 中打开总开关即可，不需要逐个任务写配置：

```toml
[jupiter.cron.worker]
    enable = true
```

如需覆盖某个任务的表达式或超时，再加对应 `[jupiter.cron.worker.tasks.<任务名>]` 条目。

### 3. 数据库维护

```go
app.RegisterWorker("optimize-db", func(ctx context.Context) error {
    // 执行数据库优化
    return db.Exec("OPTIMIZE TABLE users").Error
})
```

## 常驻内存调度

除一次性命令外，Worker 还支持在应用进程内常驻调度已注册的命令。调度器基于 `github.com/robfig/cron/v3`，由 `Application.Run()` 自动启停，无需额外入口。

### 命令权限与升级

| 注册方式 | 命令行和 `worker.Execute` | 常驻调度 | governor 和 `RunOnce` |
| --- | --- | --- | --- |
| `Register`、`RegisterFunc` | 允许 | 显式配置 `tasks` 后允许 | 仅加入调度后允许 |
| `RegisterResident(cmd, spec)`，非空表达式 | 允许 | 允许 | 允许 |
| `RegisterManual(cmd)` | 允许 | 可通过配置加入 | 允许 |
| `RegisterCLI(name, fn)` | 允许 | 禁止 | 禁止 |

升级时，如果一次性命令仍需从后台执行，把注册改为 `worker.RegisterManual(&handler.DetailsSyncToSearchCommand{})`。敏感操作使用 `worker.RegisterCLI("init-data", initData)`，即使写入 TOML 也无法调度。内置的五个 `migration:*` 命令均采用此模式。相同名字重新注册会替换原有权限。

### 配置

常驻任务有两个来源，调度器启动时合并：

1. **代码注册**：用 `worker.RegisterResident(cmd, spec)` 在注册处标注常驻任务与默认表达式，一次性的继续用 `worker.Register(cmd)`；
2. **配置 `tasks.*`**：TOML 中的 `[jupiter.cron.worker.tasks.<命令名>]`，可选地覆盖代码默认值或补充一次性命令为常驻。

```go
// 常驻任务：代码写默认 spec，任务多时 TOML 可以完全不写
worker.RegisterResident(&handler.AiPrintPollCommand{}, "@every 10s")
worker.RegisterResident(&handler.AiPrintQueryCommand{}, "*/1 * * * *")

// 一次性任务：只能用 run <任务名> 触发
worker.Register(&handler.DetailsSyncToSearchCommand{})
```

```toml
[jupiter.cron.worker]
    enable = true            # 是否启用常驻调度，默认 false
    withSeconds = false      # true 时 cron 表达式按 6 段（含秒）解析，默认 5 段；@every 不受影响
    immediatelyRun = false   # true 时调度器启动后异步立即触发每个启用任务一次
    stopTimeout = "10s"      # 可选，停止时等待在跑任务的上限，默认 10s

# 可选：覆盖代码注册的常驻任务
[jupiter.cron.worker.tasks.aiPrintPoll]
    spec = "*/1 * * * *"     # 非空才覆盖代码默认 spec；留空回退代码默认
    enable = true            # 任务级开关，未配置视为 true；false 可单独关闭该任务
    concurrent = false       # 默认 false：上次未结束则跳过本次触发；true 允许同一任务并发执行
    timeout = "5m"           # 可选，单次执行超时；不配置则不限制

# 兼容旧写法：一次性命令也可以通过 TOML 补充为常驻任务
[jupiter.cron.worker.tasks.cleanup-logs]
    spec = "0 2 * * *"
```

**合并规则**（`Scheduler.Start` 内完成）：

- 代码 `RegisterResident` 注册的常驻任务在全局 `enable = true` 时自动生效，不需要 TOML 条目；任务级默认启用、`concurrent = false`、`timeout = 0`。
- TOML 与代码同名时按**字段级合并**：`spec` 非空才覆盖代码默认，否则回退代码 spec；`timeout`、`concurrent` 写了才覆盖；`enable = false` 单独关闭该任务。
- TOML 有、但代码用 `Register` 注册为一次性的命令，仍按旧行为视为常驻任务（spec 只认 TOML）。
- 同名命令后注册的覆盖前面的：`Register` 会清除常驻标记，`RegisterResident` 会设置/更新常驻标记；`RegisterResident(cmd, "")` 等同一次性命令。
- 直接构造 `SchedulerConfig.Tasks` 传参时行为一致：与代码注册的常驻任务同名字段级合并，无同名时作为纯 TOML 条目。

### 行为说明

- **启动条件**：`enable = true` 且本次不是一次性命令模式（`run <task>`、`migration:*` 或 `--cmd`）时才会启动；执行一次性命令时一律不启动调度器。
- **表达式**：默认 5 段 cron（`分 时 日 月 周`），`withSeconds = true` 时按 6 段（`秒 分 时 日 月 周`）解析；`@every 10s` 始终可用（注意 `@every` 最小粒度为 1 秒，小于 1 秒会向上取整）。
- **并发**：同一任务默认串行，上一次未结束时下一次触发被跳过并记日志；`concurrent = true` 放开。
- **异常处理**：任务执行 panic 会被 recover 并记录堆栈；非法配置（未注册的命令名、空 `spec`、非法表达式）只记 Error 日志并跳过该项，不影响其余任务，也不阻塞启动。
- **停止**：收到 SIGINT/SIGTERM 时，应用并行关闭调度器和服务器。调度器停止触发新任务，取消在跑任务的上下文，最多等待 `stopTimeout`，超时记 Warn 日志。
- **分布式调度**使用任务级 `distributed = true`。默认各实例独立执行。旧字段 `distributedTask`、`waitLockTime`、`concurrentDelay` 仍不生效。

### 编程接口

除自动启停外，也可以直接创建 `worker.Scheduler` 供测试或自定义入口使用：

```go
s := worker.NewScheduler(&worker.SchedulerConfig{
    Enable: true,
    Tasks: map[string]worker.TaskConfig{
        "cleanup-logs": {Spec: "@every 1h", Timeout: 5 * time.Minute},
    },
})
if err := s.Start(); err != nil {
    // 处理启动失败
}
defer s.Stop()
```

- `NewScheduler(cfg *SchedulerConfig) *Scheduler`：创建调度器，不启动。
- `Start() error`：注册并启动任务；重复启动或停止后再启动返回错误。
- `Stop()`：停止调度并等待在跑任务（最多 `StopTimeout`）。
- `SchedulerConfigFromConf() *SchedulerConfig`：从 `[jupiter.cron.worker]` 读取配置。
- `DefaultScheduler() *Scheduler`：返回生命周期钩子创建的全局调度器（未启动时为 `nil`）。
- `Tasks() []TaskInfo`：列出全部已注册命令、类型、启用状态、spec、来源与上次执行结果。
- `SetEnabled(name string, enabled bool) error`：开启/关闭可调度的常驻任务，立即生效。
- `UpdateTask(ctx context.Context, name string, update TaskUpdate) error`：修改常驻任务的 `Spec`、`Enabled` 或 `Concurrent`。传入指针指定要修改的字段，`nil` 表示沿用当前值。
- `RunOnce(name string) error` 异步触发授权任务。`RunOnceID(name string) (string, error)` 还会返回本次执行的标识。
- `StopRun(runID string) error` 取消本机某次执行的 context。任务需要检查 `ctx.Done()` 或把 `ctx` 传递给数据库、HTTP 等操作。取消不会暂停后续调度，也不会强制终止 goroutine。
- `Logs(ctx, LogQuery)`：分页查询任务执行日志。
- `Output(ctx context.Context) io.Writer`：返回当前任务执行的输出 Writer，任务内写入的内容随执行日志落库到 `output` 列；每次写入默认补一个换行（内容已以 `\n` 结尾时不重复补），便于页面按行展示；不在调度任务上下文中时返回 `io.Discard`。
- `Writeln(ctx context.Context, args ...any)`：向任务输出写入一行，语义同 `fmt.Fprintln`（参数之间加空格、末尾换行）；不在调度任务上下文中时静默丢弃。

任务内记录执行输出示例：

```go
worker.RegisterFunc("todayStatistics", func(ctx context.Context) error {
    worker.Writeln(ctx, "★[2026-12-19 12:00:08] Successful")
    worker.Writeln(ctx, "抖音端原生免费短剧 页：0 条数：30/30")
    worker.Writeln(ctx, "执行时间", 6.8)
    return nil
})
```

写入的 `output` 为：

```text
★[2026-12-19 12:00:08] Successful
抖音端原生免费短剧 页：0 条数：30/30
执行时间6.8
```

## 日志存储与任务管理

配置 `store` 后，调度器启动时自动把已注册的常驻任务同步到绑定数据源，每次执行也会写入日志表。通过 governor 可以查看任务、编辑执行时间、启用或暂停调度，以及设置同一任务能否并行。未配置 `store` 时，管理设置仅在当前进程有效。

### 配置

```toml
[jupiter.cron.worker]
    enable = true
    store = "wechat"        # 复用 [jupiter.database.wechat] 连接，留空则不落库
    tablePrefix = "m_"      # 可选，表名前缀，默认 m_
    storeFailurePolicy = "stop"
    syncInterval = "5s"     # 同步设置的轮询间隔
    logRetentionDays = 30   # 示例保留 30 天，默认 0 不清理
    maxOutputSize = 1048576 # 每次执行输出上限，默认 1 MiB，按字节计算

[jupiter.cron.worker.tasks.aiPrintPoll]
    spec = "@every 10s"
    distributed = true
```

### 多实例与故障处理

同一组实例使用相同的 `store`、`tablePrefix`、任务注册、时区和 `distributed` 设置。每次管理修改只写指定字段。本机立即应用，其他实例默认每 5 秒读取一次 `spec`、`enabled` 和 `concurrent`。同步间隔内各实例显示的配置可能不同。

分布式任务使用数据库时间和 30 秒租约，每 10 秒续租一次。续租失败会请求取消任务。释放时核对持有者，过期租约可以重新领取。定时触发按计划时间去重，`@every` 按固定时间边界对齐。启动立即执行在 30 秒内去重。手动触发只争抢租约，不占用下一次计划。开启分布式后即使设置 `concurrent = true` 也保持互斥。进程崩溃、失联或任务忽略取消，都可能造成漏执行或重叠，业务写入仍需幂等。

| `storeFailurePolicy` | 初始化或首次同步失败 | 运行中读取设置失败 |
| --- | --- | --- |
| `stop`（默认） | `Start` 返回错误，应用钩子记录错误并保持调度器关闭 | 暂停新执行，下次成功同步后恢复 |
| `retry` | 间隔 1 秒，最多尝试 3 次，仍失败则停止调度 | 同 `stop` |
| `memory` | 允许按本地默认值运行，本次进程内修改不持久化 | 继续使用最近的设置 |

分布式任务必须配置存储且禁止 `memory`。未配置存储的普通任务仍可在内存中使用。启用日志清理后，启动时和之后每 24 小时按 `create_at` 分批清理，每批最多 500 条。输出采集达到上限后停止追加，结果中的 `output_truncated` 标记截断。

### 数据表

启动时自动创建三张表（`CREATE TABLE IF NOT EXISTS`，支持 MySQL/PostgreSQL/SQLite）：

- `<prefix>worker_task_logs`：执行日志，字段 `id, run_id, task, status, trigger_type, start_at, end_at, duration_ms, error, output, output_truncated, create_at`。`output` 为任务通过 `worker.Output(ctx)` 写入的内容（每次写入默认补换行），MySQL 为 `longtext`，PostgreSQL/SQLite 为 `TEXT`；旧版本已建的表在启动时自动 `ALTER TABLE` 补列。
- `<prefix>worker_task_states` 保存常驻任务设置，字段为 `id, task, spec, enabled, concurrent, update_at`，其中 `task` 唯一。新任务采用代码与 TOML 合并后的默认值，暂停的常驻任务也会同步。旧表自动补充 `spec` 和 `concurrent`，已有启停设置会保留。
- `<prefix>worker_task_leases` 保存分布式任务的持有者、到期时间、最近领取的定时周期和启动触发时间。

任务结束时写入一条日志，`status` 取 `success` / `failed` / `panic` / `timeout` / `cancelled` / `skipped`（并发跳过也记录）；`trigger_type` 取 `cron` / `immediately` / `manual`。

调度器启动时从表中读取 `spec`、`enabled` 和 `concurrent`，已有设置优先于代码和 TOML 默认值。含有分布式任务的调度器保留未注册任务状态，便于滚动升级。其他调度器启动同步时会删除当前代码已不再注册的任务状态，执行日志继续保留。共用一个数据源的应用如果注册了不同的任务，应配置不同的 `tablePrefix`。

直接修改上述三个字段会在下一次轮询时生效。通过管理接口保存后，当前进程立即应用设置。暂停会停止后续定时触发，已经开始的执行会继续，仍可手动触发任务。关闭并行后，只要该任务还有正在进行的执行，新触发就会跳过。

### governor 管理端点

端点注册在 governor 端口（默认 9093）。配置了 `authToken` 时需 `Authorization: Bearer <token>`，未配置时仅允许本机 loopback 访问。常驻调度器未运行时，端点返回 HTTP 503。

```bash
# 任务列表（全部命令，含类型、启用状态、spec、来源、上次执行结果）
curl 'http://127.0.0.1:9093/worker/tasks'

# 执行日志（分页 + 按任务/状态/时间筛选，start/end 为 Unix 秒）
curl 'http://127.0.0.1:9093/worker/logs?task=aiPrintPoll&status=failed&page=1&pageSize=20'

# 开启/关闭常驻任务（立即生效并持久化）
curl -X POST 'http://127.0.0.1:9093/worker/tasks/enable' \
    -H 'Content-Type: application/json' \
    -d '{"task":"aiPrintPoll","enabled":false}'

# 修改执行时间和并行设置，可同时传入 enabled 启用或暂停
curl -X POST 'http://127.0.0.1:9093/worker/tasks/update' \
    -H 'Content-Type: application/json' \
    -d '{"task":"aiPrintPoll","spec":"*/5 * * * *","concurrent":true}'

# 手动触发已授权任务，返回 run_id。已受理的执行仍可能因并发限制而跳过。
curl -X POST 'http://127.0.0.1:9093/worker/tasks/run' \
    -H 'Content-Type: application/json' \
    -d '{"task":"aiPrintPoll"}'

# 将 RUN_ID 替换为手动触发响应或 runs 列表中的 run_id
curl -N 'http://127.0.0.1:9093/worker/logs/stream?run_id=RUN_ID'
curl -X POST 'http://127.0.0.1:9093/worker/tasks/stop' -H 'Content-Type: application/json' -d '{"run_id":"RUN_ID"}'

# 已结束的任务按日志主键获取正文
curl 'http://127.0.0.1:9093/worker/logs/detail?id=123'
```

`state` 取 `idle`、`running`、`paused`、`invalid` 或 `unavailable`。`next_run_at` 为下次计划时间（RFC 3339），无计划时省略。`manual` 表示允许手动执行，`runs` 包含当前实例的执行标识、任务名、触发来源和开始时间。停止和 SSE 请求应发往执行实例，已结束或其他实例的执行返回 404。

SSE 从已采集的内容开始，事件依次包含 `start`、增量 `output`（JSON 字符串）、周期性 `heartbeat`、最终 `end`。接收端在 `end` 后关闭连接。任务输出由 `worker.Output(ctx)` 或 `worker.Writeln` 提供。进程意外退出可能丢失尚未落库的输出。

HTTP 日志列表和任务列表中的已落库结果默认省略正文内容。旧客户端可加 `?includeOutput=true`，也可按需读取详情。Go 接口 `Logs` 默认仍返回正文，设置 `LogQuery.Summary = true` 可跳过读取正文。

任务列表用 `resident` 标记常驻任务，`oneshot` 标记一次性命令。`source` 的值为 `code`、`toml` 或 `code+toml`，表示默认配置来源。只有常驻任务支持修改调度设置。更新请求至少包含 `spec`、`enabled`、`concurrent` 中的一个字段。省略的字段沿用当前值。

## 注意事项

1. **命令执行完成后会退出程序**：命令在 `Run()` 的 `Stage_BeforeRun` 钩子中执行，成功调用 `os.Exit(0)`、失败调用 `os.Exit(1)`，会跳过后续 `Stage_AfterStop` 等清理流程（`app.clean()` 也不会执行），仅用于一次性任务
2. **未指定 `--cmd` 时正常运行应用**，不会触发命令执行
3. **命令名称唯一**，后注册的同名命令会覆盖之前的
4. **超时时间从命令开始执行（`Stage_BeforeRun` 钩子执行）时开始计算**：`conf.OnLoaded` 阶段只解析 `--cmd-timeout`（格式错误时回落到默认 30m），真正创建 `context.WithTimeout` 是命令即将执行时
5. **命令执行依赖配置加载触发 `OnLoaded`**，命令行请携带 `--config=...`
6. **常驻调度与一次性命令互斥**：本次以 `run <task>`、`migration:*` 或 `--cmd` 方式启动时不会启动常驻调度器；常驻调度器停止时不会调用 `os.Exit`，走正常优雅停止流程
7. **任务日志存储需先配置 `store`**：`store` 指定的 gorm 数据源必须已初始化（应用里 `gorm.StdConfig(name).MustSingleton()` 之后才存在），否则按 `storeFailurePolicy` 处理，默认不会启动调度器
8. **调度设置持久化**。配置 `store` 后，管理接口在数据库写入成功后应用修改。运行期间写入失败时管理接口返回错误。

## 完整示例

```go
package main

import (
    "context"
    "fmt"
    "time"

    "github.com/weijinwen/jupiter"
    "github.com/weijinwen/jupiter/pkg/worker"
)

func main() {
    app, err := jupiter.New()
    if err != nil {
        panic(err)
    }

    // 注册数据导出命令
    worker.RegisterFunc("export-data", func(ctx context.Context) error {
        fmt.Println("开始导出数据...")

        // 检查上下文是否已取消
        select {
        case <-ctx.Done():
            return ctx.Err()
        default:
        }

        // 模拟导出操作
        time.Sleep(2 * time.Second)

        fmt.Println("数据导出完成")
        return nil
    })

    // 注册带超时的命令
    heavyCmd := worker.CommandFunc(func(ctx context.Context) error {
        fmt.Println("执行耗时操作...")

        // 模拟长时间运行
        for i := 0; i < 10; i++ {
            select {
            case <-ctx.Done():
                return fmt.Errorf("操作超时或取消")
            case <-time.After(1 * time.Second):
                fmt.Printf("进度: %d/10\n", i+1)
            }
        }

        return nil
    })

    worker.Register(worker.WithTimeout(heavyCmd, 5*time.Second))

    app.Run()
}
```

运行方式：
```bash
# 正常启动应用
go run main.go

# 执行导出命令（默认30分钟超时，需 --config）
go run main.go --config=config.toml --cmd=export-data

# 执行带超时的命令（CommandFunc 名称为 anonymous；--cmd-timeout 会覆盖内部 WithTimeout 之外的执行上下文超时）
go run main.go --config=config.toml --cmd=anonymous --cmd-timeout=10s
```

## 下一步

- 了解 [工具函数](./utils.md)
- 学习 [日志组件](./xlog.md)
- 探索 [配置系统](./config.md)
- 查看 [快速开始](./quickstart.md)
