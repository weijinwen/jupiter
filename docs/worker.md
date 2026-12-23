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

升级时，如果一次性命令仍需从后台执行，把注册改为 `worker.RegisterManual(&handler.DetailsSyncToSearchCommand{})`。敏感操作使用 `worker.RegisterCLI("init-data", initData)`，即使写入 TOML 也无法调度。内置的 [SQL 迁移命令](./stores.md#迁移命令)均采用此模式。相同名字重新注册会替换原有权限。

### 配置

常驻任务有两个来源，调度器启动时合并：

1. **代码注册**：用 `worker.RegisterResident(cmd, spec)` 在注册处标注常驻任务与默认表达式，一次性的继续用 `worker.Register(cmd)`；
2. **配置 `tasks.*`**：TOML 中的 `[jupiter.cron.worker.tasks.<命令名>]`，可选地覆盖代码默认值或补充一次性命令为常驻。

```go
// 常驻任务：代码写默认 spec，任务多时 TOML 可以完全不写
worker.RegisterResident(&handler.AiPrintPollCommand{}, "@every 10s",
    worker.WithDisplayName("打印任务轮询"),
    worker.WithDescription("查询待处理的打印任务"),
    worker.WithGroup("打印服务"),
)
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
    maxConcurrency = 8       # 单个调度器的并发上限，默认 0 不限制

# 可选：覆盖代码注册的常驻任务
[jupiter.cron.worker.tasks.aiPrintPoll]
    spec = "*/1 * * * *"     # 非空才覆盖代码默认 spec；留空回退代码默认
    enable = true            # 任务级开关，未配置视为 true；false 可单独关闭该任务
    concurrent = false       # 默认 false：上次未结束则跳过本次触发；true 允许同一任务并发执行
    displayName = "打印任务轮询"
    description = "查询待处理的打印任务"
    group = "打印服务"
    timeout = "5m"           # 每次尝试的超时，默认 0 不限制
    retry = 3                # 首次失败后最多再试 3 次，默认 0
    retryInterval = "5s"
    retryBackoff = 2.0
    retryMaxInterval = "15s"

# 兼容旧写法：一次性命令也可以通过 TOML 补充为常驻任务
[jupiter.cron.worker.tasks.cleanup-logs]
    spec = "0 2 * * *"
```

**合并规则**（`Scheduler.Start` 内完成）：

- 代码 `RegisterResident` 注册的常驻任务在全局 `enable = true` 时自动生效，不需要 TOML 条目；任务级默认启用、`concurrent = false`、`timeout = 0`。
- 同名任务的 `spec`、`displayName`、`description`、`group` 优先使用 TOML 非空值，其余沿用注册时的值。展示名为空时显示命令名。分组和展示名不改变调度、日志查询和管理接口使用的命令名。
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

### 并发与失败重试

`maxConcurrency` 控制当前调度器所有任务共用的名额，适用于定时、启动和手动触发。达到上限时直接记录 `skipped`，不排队。单任务的 `concurrent = true` 仍受此限制。多个实例各自计算上限。命令行直接调用和 `worker.Execute` 不经过调度器。

只有返回错误或尝试超时才自动重试。每次尝试创建独立的超时上下文，任务需要响应取消信号。整个过程沿用同一 `run_id`，保留并发名额和分布式租约，输出按执行顺序累计。退避期间手动停止或关闭调度器会取消等待。主动取消、跳过、panic 和租约获取失败不会自动重试。有写入副作用的任务应先保证幂等。

上例总共最多尝试 4 次，重试前分别等待 5、10、15 秒。`retryInterval` 默认 1 秒，`retryBackoff` 默认 2，设为 1 表示固定间隔。`retryMaxInterval` 默认取 1 分钟和初始间隔中的较大值。零值采用默认参数。负并发数、负超时、负重试次数、负等待时间、非零倍数小于 1 或上限小于初始间隔会使 `Start` 返回错误。

### 失败告警

应用可在启动调度器之前注册默认回调。只在最终失败、超时、panic 或识别出中断时调用。重试后成功、正常取消和跳过均不会触发。告警回调在执行名额释放后调用，收到的 `TaskLog` 是副本。

```go
worker.SetFailureHandler(func(ctx context.Context, result worker.TaskLog) {
    log.Printf("任务 %s 执行 %s 最终状态 %s，重试 %d 次，错误 %s",
        result.Task, result.RunID, result.Status, result.RetryCount, result.Error)
})
```

也可以用 `s.SetFailureHandler(fn)` 单独指定调度器回调，传入 `nil` 恢复应用默认值。回调可能并发运行，应遵守 10 秒的上下文截止时间。框架捕获回调 panic，不改变任务结果。回调不提供持久化投递，接入通知服务时可使用 `run_id` 去重。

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
- `UpdateTask(ctx context.Context, name string, update TaskUpdate) error`：修改常驻任务的 `Spec`、`Enabled`、`Concurrent`、`Timeout`、`Distributed`、`DisplayName`、`Description`、`Group`。仅更新非空指针字段，`Timeout` 的类型为 `*time.Duration`；开启 `Distributed` 需要已配置 `store` 且 `storeFailurePolicy` 不能为 `memory`。
- `ResetTask(ctx, name) error` 恢复代码和 TOML 合并后的默认调度设置，包括启停、表达式、并行、超时、分布式和展示信息（`display_name`、`description`、`group`）。恢复可能重新启用已暂停的任务。
- `Stats(ctx, task, start, end) ([]TaskStats, error)` 按任务名和开始时间查询统计。空任务名查询全部，时间传 0 表示不限制。
- `RunOnce(name string) error` 异步触发授权任务。`RunOnceID(name string) (string, error)` 还会返回本次执行的标识。
- `Running(ctx, task, instanceID) ([]RunInfo, error)` 返回本机及共享存储中其他实例的运行记录。筛选项传空字符串表示全部。
- `Instances(ctx) ([]InstanceInfo, error)` 返回实例会话、心跳和在线状态。内存模式只返回本机。
- `StopRun(runID string) error` 和 `StopRunContext(ctx, runID) error` 请求取消指定执行。本机直接取消，跨实例通过共享数据库投递请求。任务需要检查 `ctx.Done()` 或把 `ctx` 传递给数据库、HTTP 等操作。取消不会暂停后续调度，也不会强制终止 goroutine。
- `RetryRun(ctx, runID) (string, error)` 和 `RetryLog(ctx, id uint64) (string, error)` 根据失败记录异步发起一次手动执行，返回新 `run_id`。后者也支持没有执行标识的旧日志。
- `Logs(ctx, LogQuery)`：分页查询任务执行日志。
- `Output(ctx context.Context) io.Writer`：返回当前任务执行的输出 Writer，任务内写入的内容随执行日志落库到 `output` 列；每次写入默认补一个换行（内容已以 `\n` 结尾时不重复补），便于页面按行展示；不在调度任务上下文中时返回 `io.Discard`。
- `Writeln(ctx context.Context, args ...any)`：向任务输出写入一行，语义同 `fmt.Fprintln`（参数之间加空格、末尾换行）；不在调度任务上下文中时静默丢弃。

### 上报执行进度

调度器触发的任务可以调用 `worker.SetProgress(ctx, percent)` 上报 0 到 100 的整数。超出范围、上下文已取消或没有调度执行上下文时返回错误。只更新内存，业务调用无需等待数据库。初始值为 0，自动重试沿用上一次进度，业务可以重新上报 0。成功结束自动置为 100，失败、取消或超时保留最后一次进度。请以 `status` 判断最终结果。

```go
func importPages(ctx context.Context, pages int, load func(context.Context, int) error) error {
    for i := 1; i <= pages; i++ {
        if err := load(ctx, i); err != nil {
            return err
        }
        worker.Writeln(ctx, "已完成第", i, "页")
        if err := worker.SetProgress(ctx, i*100/pages); err != nil {
            return err
        }
    }
    return nil
}
```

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
    schema = ""            # 可选，仅 PostgreSQL，例如 "ops"
    schemaMode = "auto"     # auto / validate / manual
    instanceId = "worker-1" # 可选，服务器唯一标识；留空按 APP_INSTANCE -> POD_NAME -> <hostname>:<pid> 生成
    hostName = "node-01"    # 可选，机器名；留空按 os.Hostname() -> POD_NAME -> APP_HOST -> unknown 获取
    storeFailurePolicy = "stop"
    syncInterval = "5s"     # 同步设置的轮询间隔
    outputFlushInterval = "1s" # 执行中分批保存输出和进度，非正值使用默认 1 秒
    logRetentionDays = 30   # 示例保留 30 天，默认 0 不清理
    maxOutputSize = 1048576 # 每次执行输出上限，默认 1 MiB，按字节计算

[jupiter.cron.worker.tasks.aiPrintPoll]
    spec = "@every 10s"
    distributed = true
```

### 多实例与故障处理

启用共享存储后，每次调度器启动都会生成独立的 `session_id`，同名实例重启也可以区分。实例使用数据库时间登记启动、每 10 秒发送一次心跳，正常停止时标记离线。最近 30 秒内有心跳且未停止的会话显示 `online=true`。每小时清理超过 7 天无心跳的实例记录。实例在线状态和单次执行的心跳分别判断。

跨实例查看与停止依赖共享数据库，不需要各实例之间直接发送 HTTP 请求。非分布式任务同样可用。滚动升级期间旧实例不会处理远程停止请求，旧版任务仍需向执行实例发起停止操作。

同一组实例使用相同的 `store`、`tablePrefix`、任务注册、时区。每次管理修改只写指定字段。本机立即应用，其他实例默认每 5 秒读取一次 `spec`、`enabled`、`concurrent`、`distributed`、`timeout_ns`、`display_name`、`description` 和 `task_group`。同步间隔内各实例显示的配置可能不同。

分布式任务使用数据库时间和 30 秒租约，每 10 秒续租一次。续租失败会请求取消任务。释放时核对持有者，过期租约可以重新领取。定时触发按计划时间去重，`@every` 按固定时间边界对齐。启动立即执行在 30 秒内去重。手动触发只争抢租约，不占用下一次计划。开启分布式后即使设置 `concurrent = true` 也保持互斥。进程崩溃、失联或任务忽略取消，都可能造成漏执行或重叠，业务写入仍需幂等。

| `storeFailurePolicy` | 初始化或首次同步失败 | 运行中读取设置失败 |
| --- | --- | --- |
| `stop`（默认） | `Start` 返回错误，应用钩子记录错误并保持调度器关闭 | 暂停新执行，下次成功同步后恢复 |
| `retry` | 间隔 1 秒，最多尝试 3 次，仍失败则停止调度 | 同 `stop` |
| `memory` | 允许按本地默认值运行，本次进程内修改不持久化 | 继续使用最近的设置 |

分布式任务必须配置存储且禁止 `memory`。未配置存储的普通任务仍可在内存中使用。启用日志清理后，启动时和之后每 24 小时按 `create_at` 分批清理，每批最多 500 条，保留所有运行中的记录。输出采集达到上限后停止追加，结果中的 `output_truncated` 标记截断。

### 数据表

配置 `store` 后，`schemaMode` 控制启动及首次管理操作时如何准备表结构。支持 MySQL、PostgreSQL 和 SQLite。

对于 PostgreSQL，可设置 `schema = "ops"`，让五张 Worker 表使用已有的 `ops` schema。Worker 复用 `store` 指定的数据源，应用查询继续使用原有的 `search_path`。留空时 Worker 也沿用数据源的默认 schema 解析规则。已有 Worker 表及数据需要按实际情况迁移到新指定的 schema。

| 模式 | 行为 |
| --- | --- |
| `auto`（默认，含空值） | 自动创建五张表，为旧表补充字段、创建索引。需要 DDL 权限。 |
| `validate` | 只读检查五张表的必需列、日志表与变更审计表的 `id` 唯一键、状态表和租约表的 `task` 唯一键、实例表 `session_id` 唯一键。不会修改结构，不检查完整类型、默认值或性能索引。 |
| `manual` | 跳过建表及结构检查，由外部迁移流程准备表。表不完整时可能在首次同步或后续执行时失败。 |

使用独立部署命令时，可在初始化对应 GORM 单例后调用 `worker.MigrateTaskStore("wechat", "m_")` 并检查返回错误。指定了 `schema` 时，从调度器配置调用 `cfg.MigrateTaskStore()`。两种调用均显式执行与 `auto` 相同的建表和升级操作，不登记 Goose 版本。也可以通过[版本化 SQL 迁移](./stores.md#版本化迁移)管理结构。应用进程使用相同的 schema、前缀和 `schemaMode = "validate"`，配合 `storeFailurePolicy = "stop"` 在结构缺失时停止调度。

三种模式都会正常同步任务状态、写入执行日志和更新租约，因此运行账号仍需相应的数据读写权限。未知模式会报错，存储初始化和同步失败沿用上方的故障策略。以下自动补列行为只适用于 `auto`。

- `<prefix>worker_task_logs` 保存执行日志，字段为 `id, run_id, instance_id, session_id, hostname, task, status, trigger_type, start_at, end_at, duration_ms, heartbeat_at, retry_count, progress, stop_requested, retry_of, retry_of_id, error, output, output_truncated, create_at`。新增 `run_id` 和 `(session_id, status, stop_requested)` 索引。`output` 使用 MySQL 的 `longtext` 或 PostgreSQL/SQLite 的 `TEXT`。
- `<prefix>worker_task_changes` 保存配置操作，主键为自增 `id`，按 `(task, id)` 建索引。使用 `validate` 或 `manual` 的项目需提前建表，或在部署时通过 `MigrateTaskStore` 升级。
- `<prefix>worker_instances` 以 `session_id` 为主键，保存 `instance_id, hostname, started_at, heartbeat_at, stopped_at`，时间均为 Unix 秒。使用 `validate` 或 `manual` 的项目需要在启动新版本前创建此表、补齐日志表的新列及索引。可使用上方的 `MigrateTaskStore`。
- `<prefix>worker_task_states` 保存常驻任务设置，字段为 `id, task, spec, enabled, concurrent, distributed, timeout_ns, display_name, description, task_group, update_at`，其中 `task` 唯一。新任务采用代码与 TOML 合并后的默认值，暂停的常驻任务也会同步。旧表自动补列。`timeout_ns` 保存动态超时的纳秒值，NULL 沿用本地配置，0 表示显式取消超时。管理接口拒绝负值，直接写入数据库的负值会被忽略，调度器沿用本地默认超时。`distributed` 为 NULL 时沿用本地配置，修改后会同步到所有实例；开启时要求已配置 `store` 且 `storeFailurePolicy` 不能为 `memory`。`display_name`、`description`、`task_group` 为 NULL 时沿用代码/TOML 默认值。
- `<prefix>worker_task_leases` 保存分布式任务的持有者、到期时间、最近领取的定时周期和启动触发时间。

### 运行记录与异常中断

启用存储后，调度器在进入业务代码前插入 `running` 记录，每次重试前更新 `retry_count`。退避期间取消或写入重试次数失败时，尚未开始的尝试不计入最终统计。业务结束后更新同一条记录的耗时、结束时间、输出和最终状态。正常终态有 `success`、`failed`、`panic`、`timeout`、`cancelled`。没有进入业务代码的跳过事件直接写入 `skipped`。触发来源仍为 `cron`、`immediately`、`manual`。无法写入开始记录时，默认阻止业务执行并报告失败，显式使用 `memory` 策略时可以继续。

执行过程中，调度器按 `outputFlushInterval` 批量追加新增输出并更新进度。没有变化时跳过写入。写入失败后下次用完整快照校正，结束时再保存完整输出。所有更新都校验日志主键、`run_id` 和运行状态。实例异常退出时，已经保存的内容可以通过日志详情查看，最后一批未写入的内容可能丢失。

如果带正文的终态更新失败，调度器会在写入时限内再尝试一次，保留已经写入的正文并省略原始错误详情，优先保存执行状态。丢弃输出时会设置 `output_truncated`。若数据库持续不可用，仍可能留下未更新的运行记录。

日志表自动创建 `(status, heartbeat_at)` 联合索引。心跳使用数据库时间，每 10 秒刷新一次。启动时和之后每 30 秒检查一次，超过 60 秒未刷新且仍为 `running` 的记录会标为 `interrupted`，以最后心跳估算结束时间。多实例仅由成功更新该记录的实例告警。中断记录不会自动补跑。长时间数据库失联也可能导致误判，迟到的完成事件不会覆盖中断结果。

调度器启动时从表中读取 `spec`、`enabled`、`concurrent`、`distributed`、`timeout_ns`、`display_name`、`description` 和 `task_group`，已有设置优先于代码和 TOML 默认值。只要本地或数据库状态存在分布式任务，调度器就保留未注册任务状态，便于滚动升级。其他调度器启动同步时会删除当前代码已不再注册的任务状态，执行日志继续保留。共用一个数据源的应用如果注册了不同的任务，应配置不同的 `tablePrefix`。

直接修改上述字段会在下一次轮询时生效。通过管理接口保存后，当前进程立即应用设置。暂停会停止后续定时触发，已经开始的执行会继续，仍可手动触发任务。关闭并行后，只要该任务还有正在进行的执行，新触发就会跳过。切换 `distributed` 会重新挂载定时计划，使 `@every` 任务即时切换对齐边界。

### 任务配置变更审计

`UpdateTask`、`SetEnabled`、`ResetTask` 和 governor 的 `update`、`enable`、`reset` 成功后各记录一次。提交相同配置也保留操作记录。初始化、轮询、直接修改数据库和失败请求不生成记录。启用存储后，调度器在同一事务内读取最新设置、修改配置并写入审计。写入审计失败会回滚配置。本机内存模式仅保留最近 200 条，重启后清空。执行日志的清理策略不删除配置审计。

- `before` 和 `after` 保存可编辑字段的有效值，包括 cron 表达式、开关、并发、分布式、超时、显示名、说明和分组。超时用 Go 时长字符串表示。
- `action` 为 `enable`、`disable`、`update` 或 `reset`。`source` 为 `go` 或 `governor`，另有 `task`、`instance_id`、`session_id`、`changed_at`（Unix 毫秒）。HTTP 记录直接连接地址 `peer`，共享令牌无法识别个人。应用或认证中间件可用 `worker.WithTaskActor(ctx, verifiedUserID)` 传入已确认的身份，未设置时省略 `actor`。不要将令牌写入身份或任务描述。
- `s.TaskChanges(ctx, task, beforeID, limit)` 返回 `([]worker.TaskChange, error)`。任务名为空查询全部，按 ID 降序。首次传 0，下一页传上一页最后一条的 ID。默认 20 条，上限 100 条。

```go
ctx = worker.WithTaskActor(ctx, verifiedUserID)
enabled := false
if err := s.UpdateTask(ctx, "aiPrintPoll", worker.TaskUpdate{Enabled: &enabled}); err != nil {
    return err
}
changes, err := s.TaskChanges(ctx, "aiPrintPoll", 0, 20)
```

### governor 管理端点

端点注册在 governor 端口（默认 9093）。配置了 `authToken` 时需 `Authorization: Bearer <token>`，未配置时仅允许本机 loopback 访问。常驻调度器未运行时，端点返回 HTTP 503。

```bash
# 任务列表（全部命令，含类型、启用状态、spec、来源、上次执行结果）
curl 'http://127.0.0.1:9093/worker/tasks'

# 配置操作记录，task 可选，翻页时加 &before_id=上一页最后一条的ID
curl 'http://127.0.0.1:9093/worker/tasks/changes?task=aiPrintPoll&limit=20'

# 单个任务详情，默认省略最近一次的输出，按需添加 &includeOutput=true
curl 'http://127.0.0.1:9093/worker/tasks/detail?task=aiPrintPoll'

# 正在执行的任务，task 和 instance_id 均可省略
curl 'http://127.0.0.1:9093/worker/tasks/running?task=aiPrintPoll&instance_id=worker-1'

# 调度实例列表，current 表示接收本次请求的会话
curl 'http://127.0.0.1:9093/worker/instances'

# 执行日志（分页 + 按实例/任务/状态/时间筛选，start/end 为 Unix 秒）
curl 'http://127.0.0.1:9093/worker/logs?instance_id=worker-1&task=aiPrintPoll&status=failed&page=1&pageSize=20'

# 开启/关闭常驻任务（立即生效并持久化）
curl -X POST 'http://127.0.0.1:9093/worker/tasks/enable' \
    -H 'Content-Type: application/json' \
    -d '{"task":"aiPrintPoll","enabled":false}'

# 修改执行时间和并行设置，可同时传入 enabled 启用或暂停
curl -X POST 'http://127.0.0.1:9093/worker/tasks/update' \
    -H 'Content-Type: application/json' \
    -d '{"task":"aiPrintPoll","spec":"*/5 * * * *","concurrent":true}'

# 修改超时，传 "0" 可取消超时。只影响后续新执行。
curl -X POST 'http://127.0.0.1:9093/worker/tasks/update' -H 'Content-Type: application/json' -d '{"task":"aiPrintPoll","timeout":"90s"}'

# 动态开启或关闭单个任务的分布式租约（需配置 store 且 storeFailurePolicy != "memory"）
curl -X POST 'http://127.0.0.1:9093/worker/tasks/update' -H 'Content-Type: application/json' -d '{"task":"aiPrintPoll","distributed":true}'

# 修改任务展示名、描述和分组（编辑接口返回更新后的完整任务详情）
curl -X POST 'http://127.0.0.1:9093/worker/tasks/update' -H 'Content-Type: application/json' -d '{"task":"aiPrintPoll","display_name":"打印轮询","description":"拉取待处理任务","group":"打印"}'

# 恢复调度默认值，清除动态超时覆盖
curl -X POST 'http://127.0.0.1:9093/worker/tasks/reset' -H 'Content-Type: application/json' -d '{"task":"aiPrintPoll"}'

# 查询按任务汇总的统计，可选 task、start 和 end（Unix 秒）
curl 'http://127.0.0.1:9093/worker/stats?task=aiPrintPoll'

# 手动触发已授权任务，返回 run_id。已受理的执行仍可能因并发限制而跳过。
curl -X POST 'http://127.0.0.1:9093/worker/tasks/run' \
    -H 'Content-Type: application/json' \
    -d '{"task":"aiPrintPoll"}'

# 将 RUN_ID 替换为手动触发响应或 runs 列表中的 run_id
curl -N 'http://127.0.0.1:9093/worker/logs/stream?run_id=RUN_ID'
curl -X POST 'http://127.0.0.1:9093/worker/tasks/stop' -H 'Content-Type: application/json' -d '{"run_id":"RUN_ID"}'

# 已结束的任务按日志主键获取正文
curl 'http://127.0.0.1:9093/worker/logs/detail?id=123'

# 重试失败记录，run_id 与 id 二选一
curl -X POST 'http://127.0.0.1:9093/worker/tasks/retry' \
    -H 'Content-Type: application/json' -d '{"run_id":"FAILED_RUN_ID"}'
```

`state` 取 `idle`、`running`、`paused`、`invalid` 或 `unavailable`。`next_run_at` 为下次计划时间（RFC 3339），无计划时省略。`manual` 表示允许手动执行。`GET /worker/tasks` 保持本机视角。详情接口按本机注册名读取任务配置，合并各实例的 `runs`，有存储时读取该任务日志主键最大的记录作为 `last_run`。运行列表返回数组，包含 `run_id`、`instance_id`、`session_id`、`progress`、`stop_requested` 和重试信息。远程执行以数据库中尚未过期的运行记录为准。

**跨实例停止**。请求使用 `run_id`，远程请求将该条运行记录的 `stop_requested` 设为真。执行实例有任务运行时每秒查询一次本会话的停止请求，并在自动重试前再次检查。返回 `cancellation_requested=true` 表示已受理，最终状态以执行日志为准。任务可能在请求送达前正常结束。远程执行必须已落库、仍在运行且执行心跳未过期。所属调度会话也必须在线，已停止或最近 30 秒内没有心跳的会话无法接收请求。

**实时订阅**。SSE 从已采集的内容开始，发送 `start`、`progress`（初始值和变化时的百分比）、增量 `output`（JSON 字符串）、周期性 `heartbeat` 和最终 `end`。本机每 250 毫秒读取内存，其他实例每秒按字符偏移查询已保存的增量，延迟还取决于 `outputFlushInterval`。开始订阅时找不到运行记录返回 404。订阅后若远程日志不可用，发送 `error`。客户端收到 `end` 或 `error` 应关闭连接。

**手动重试**。仅接受 `failed`、`panic`、`timeout` 和 `interrupted` 记录。无存储时仅可用 `run_id` 重试本机该任务最近一次失败。接收请求的实例使用当前代码和配置重新执行，重新检查手动权限、并发限制及租约。只允许命令行执行的命令无法通过历史记录触发。原日志保留，新记录使用 `manual` 来源并通过 `retry_of` 和 `retry_of_id` 关联原执行标识和日志主键。每次请求都是独立触发，重复提交前应确认业务幂等。

HTTP 日志列表和任务列表中的已落库结果默认省略正文内容。旧客户端可加 `?includeOutput=true`，也可按需读取详情。Go 接口 `Logs` 默认仍返回正文，设置 `LogQuery.Summary = true` 可跳过读取正文。

任务列表用 `resident` 标记常驻任务，`oneshot` 标记一次性命令。`source` 的值为 `code`、`toml` 或 `code+toml`，表示默认配置来源。只有常驻任务支持修改调度设置。更新请求至少包含 `spec`、`enabled`、`concurrent`、`timeout`、`distributed`、`display_name`、`description`、`group` 中的一个字段；省略的字段沿用当前值。编辑接口（`update`/`enable`/`reset`）返回更新后的完整任务对象（同时保留 `task` 字段兼容旧调用方）。任务列表和 `runs[]` 会返回当前实例的 `instance_id`、`hostname`，任务列表还返回重试策略与 `runs[].retry_count`。

### 统计口径

`GET /worker/stats` 的 `data` 按任务名排序。有存储时统计共享日志，时间过滤按 `start_at`，包含起止秒。已清理日志不参与统计。内存模式仅累计本实例启动以来的数据，不支持按时间过滤。

| 字段 | 含义 |
| --- | --- |
| `total`、`running`、`skipped`、`cancelled` | 触发总数及运行中、跳过、取消的次数 |
| `success`、`failed` | 成功和最终失败数。失败包含普通错误、`panic`、`timeout` 和 `interrupted`，后三项也分别返回 |
| `retries` | 各次执行的重试次数之和。重试不增加触发总数 |
| `success_rate` | 成功数除以成功和最终失败总数，返回 0 到 100 的百分数 |
| `average_duration_ms` | 成功和最终失败的平均总耗时，包含退避时间，单位毫秒 |

运行中、跳过、主动取消均不进入成功率和平均耗时的分母。没有可计入的结果时，两项指标都返回 0。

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
