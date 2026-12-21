# Jupiter 核心模块

本文档介绍 Jupiter 框架的核心模块，包括应用管理、生命周期钩子、信号处理、单例模式、错误种类与模块标识、指标采集和常量定义等。

## 概述

Jupiter 核心模块提供了微服务应用的基础能力，包括应用生命周期管理、优雅停机、信号处理、单例管理、统一错误种类与模块标识、指标采集等功能。

## 应用管理 (Application)

Application 是 Jupiter 框架的核心入口，负责管理服务器、Worker 和应用生命周期。

### 基本使用

```go
package main

import (
    "github.com/weijinwen/jupiter/pkg/core/application"
)

func main() {
    // 创建应用实例（内部会解析 flags，例如 --config）
    app, err := application.New()
    if err != nil {
        panic(err)
    }

    // 注册服务器（仅登记，实际启动发生在 Run）
    // app.Serve(server1, server2, ...)

    // 运行应用（阻塞直到收到退出信号）
    if err := app.Run(); err != nil {
        panic(err)
    }
}
```

### 配置选项

```go
// New 接收的是初始化函数（依次执行，遇错即返回），不是 Option
app, err := application.New(
    func() error {
        // 初始化逻辑
        return nil
    },
)

// 隐藏启动 Banner（注意：必须在 initialize 之前设置；
// DefaultApp()/New() 会立即执行 initialize 并打印 Banner，创建后再赋值不会生效。
// 如需隐藏，可使用零值实例：app := &application.Application{HideBanner: true}; _ = app.Startup()）

// 零值实例的内部字段惰性初始化，直接调用 Serve/Run/Stop/GracefulStop 不会 panic；
// 但只有 Startup()（或 New/DefaultApp）才会解析命令行参数并加载配置。
app := &application.Application{
    HideBanner:          true,
    GracefulStopTimeout: 10 * time.Second, // 信号/异常触发优雅停机的超时，零值为 3s
}
if err := app.Startup(); err != nil { // 参数解析失败会在此返回
    panic(err)
}
```

### 方法说明

| 方法 | 说明 |
|------|------|
| `New(fns ...func() error) (*Application, error)` | 创建并初始化应用实例，依次执行 `fns`（`xgo.SerialUntilError`），返回 error |
| `DefaultApp() *Application` | 创建默认应用实例（立即初始化，不执行额外 `fns`） |
| `Startup(fns ...func() error) error` | 初始化应用并依次执行 `fns`；可重复调用（初始化只执行一次）；参数解析失败时返回该错误且不执行 `fns` |
| `WithOptions(options ...Option)` | 应用 Option（目前仅 `WithDisable`）；须在 `Startup` 之前调用才对参数解析生效 |
| `Serve(s ...server.Server) error` | 注册供 `Run` 启动的服务器。停机开始后返回 `ErrStopped` |
| `Run(servers ...server.Server) error` | 追加服务器，执行 `Stage_BeforeRun` 钩子，启动全部服务器并阻塞至停机流程（含 `Stage_AfterStop`）完成。任一 server 的 `Serve` 返回错误时，自动以 `GracefulStopTimeout` 触发优雅停机并返回该错误；停机后再次调用返回 `ErrStopped` |
| `Stop() error` | 立即停止应用（`Stage_BeforeStop` → 并行停止 worker 与各 server 的 `Stop` → 等待 `Serve` 退出 → `Stage_AfterStop`），返回各 server 停止错误的 `errors.Join` 汇总 |
| `GracefulStop(ctx context.Context) error` | 优雅停止应用（流程同 `Stop`，按传入 ctx 调用各 server 的 `GracefulStop`）；`Stop`/`GracefulStop` 只执行一次，重复调用返回首次结果 |
| `RegisterHooks(stage hooks.Stage, fns ...func())` | 注册生命周期钩子 |
| `RegisterWorker(name string, fn func(ctx context.Context) error)` | 注册 Worker（等价 `worker.RegisterFunc`） |

### 应用选项

```go
// pkg/core/application/option.go
type Option func(a *Application)

type Disable int

const (
    DisableParserFlag Disable = 1 // 禁用命令行参数解析
)

// 使用方式：须在 Startup 之前设置（New/DefaultApp 创建时已解析参数）
app := &application.Application{}
app.WithOptions(application.WithDisable(application.DisableParserFlag))
_ = app.Startup()
```

> 仅保留 `DisableParserFlag`，它在 `parseFlags` 中被检查并跳过 `flag.Parse()`；根包同样导出 `jupiter.WithDisable(jupiter.DisableParserFlag)`。零值实例调用 `WithDisable` 不会 panic（内部字段惰性初始化）。

## 生命周期钩子 (Hooks)

Jupiter 支持在应用生命周期的不同阶段执行钩子函数。

### 钩子阶段

```go
// pkg/core/hooks/hooks.go
type Stage int

const (
    Stage_BeforeLoadConfig Stage = iota // 加载配置前
    Stage_AfterLoadConfig               // 加载配置后
    Stage_BeforeRun                     // 应用启动前（Run 中执行）
    Stage_BeforeStop                    // 应用停止前
    Stage_AfterStop                     // 应用停止后
    StageMax
)
```

说明：

- `Stage` 是 `int` 类型，`String()` 返回 `"BeforeLoadConfig"`、`"AfterLoadConfig"`、`"BeforeRun"`、`"BeforeStop"`、`"AfterStop"`（不是小写下划线形式）。
- `Do(stage)` 会按注册的逆序（后注册的先执行）依次调用该阶段钩子。
- 根包 `jupiter.go` 另外导出了 `StageBeforeStop`、`StageAfterStop`（类型为 `uint32`，等于对应 `hooks.Stage` 的数值），供兼容旧写法使用。

### 注册钩子

```go
app := application.DefaultApp()

// 注册启动前钩子
app.RegisterHooks(hooks.Stage_BeforeRun, func() {
    log.Println("应用即将启动...")
})

// 注册停止后钩子
app.RegisterHooks(hooks.Stage_AfterStop, func() {
    log.Println("应用已停止")
})
```

## 信号处理 (Signals)

Jupiter 自动监听系统信号，实现优雅停机。

### 支持的信号

| 信号 | 行为 |
|------|------|
| `SIGINT` | 优雅停机（`GracefulStop`） |
| `SIGTERM` | 优雅停机（`GracefulStop`，仅非 Windows） |
| `SIGQUIT` | 立即停止（调用 `Stop()`） |

补充说明：

- 非 Windows 平台监听 `SIGQUIT`、`os.Interrupt`（SIGINT）、`SIGTERM`；Windows 平台仅监听 `SIGQUIT` 与 `os.Interrupt`。
- `Application.waitSignals` 收到优雅停机信号后，以 `Application.GracefulStopTimeout`（零值时默认 3 秒）超时的 context 调用 `GracefulStop`。
- 收到第二次信号时会直接 `os.Exit(128 + 信号值)` 强制退出。

### 自定义信号处理

```go
import (
    "github.com/weijinwen/jupiter/pkg/core/signals"
)

// 自定义信号处理
signals.Shutdown(func(grace bool) {
    if grace {
        // 优雅停机
        log.Println("收到优雅停机信号")
    } else {
        // 立即停止
        log.Println("收到立即停止信号")
    }
})
```

## 单例管理 (Singleton)

Jupiter 提供了单例管理器，用于管理全局单例实例。

### 基本使用

```go
import (
    "github.com/weijinwen/jupiter/pkg/core/constant"
    "github.com/weijinwen/jupiter/pkg/core/singleton"
)

// 存储单例（module 参数类型为 constant.Module）
singleton.Store(constant.ModuleClientRedis, "name", instance)

// 加载单例
if val, ok := singleton.Load(constant.ModuleClientRedis, "name"); ok {
    instance := val.(*MyType)
    // 使用 instance
}
```

说明：单例在包内部以 `cast.ToString(int(module)) + key` 作为 sync.Map 的键（模块编号与 key 之间没有分隔符，同一模块内请保证 key 唯一）。

### 使用场景

- 数据库连接池
- Redis 客户端
- 配置管理器
- 日志实例

## 错误种类与模块标识 (ECode)

`pkg/core/ecode` 提供统一的错误种类（ErrKind）与模块标识（Mod）字符串常量，当前不包含数值错误码或错误码类型。

### 常量定义

```go
// pkg/core/ecode/unified.go
const (
    // 统一 Err Kind
    ErrKindUnmarshalConfigErr = "unmarshal config err"
    ErrKindListenErr          = "listen err"
    ErrKindAny                = "any"

    // 统一模块信息
    ModApp           = "app"           // 应用模块
    ModProc          = "proc"          // 进程/自动 GOMAXPROCS 等
    ModClientRedis   = "client.redis"  // Redis 客户端
    ModeClientResty  = "client.resty"  // HTTP 客户端（注意源码拼写为 ModeClientResty）
)
```

## 指标采集 (Metric)

Jupiter 内置了基于 Prometheus 的指标采集能力，所有指标通过 `prometheus.MustRegister` 注册到默认 Registry。

### 指标类型

#### Counter（计数器）

```go
import (
    "github.com/weijinwen/jupiter/pkg/core/metric"
)

// 通过 Opts 创建 CounterVec
counter := metric.CounterVecOpts{
    Namespace: "jupiter",
    Subsystem: "http",
    Name:      "requests_total",
    Help:      "Total number of HTTP requests",
    Labels:    []string{"method", "path"},
}.Build()

// 使用 CounterVec（按标签顺序传参）
counter.Inc("GET", "/api/users")
counter.Add(2, "POST", "/api/users")
```

也可使用快捷函数 `metric.NewCounterVec(name string, labels []string)`。

#### Gauge（仪表盘）

```go
// 创建 GaugeVec
gauge := metric.GaugeVecOpts{
    Namespace: "jupiter",
    Subsystem: "http",
    Name:      "active_connections",
    Help:      "Number of active connections",
    Labels:    []string{"host"},
}.Build()

// 使用 GaugeVec（无 Dec 方法）
gauge.Set(100, "host-1")
gauge.Inc("host-1")
gauge.Add(10, "host-1")
```

也可使用快捷函数 `metric.NewGaugeVec(name string, labels []string)`。

#### Histogram（直方图）

```go
// 创建 HistogramVec
histogram := metric.HistogramVecOpts{
    Namespace: "jupiter",
    Subsystem: "http",
    Name:      "request_duration_seconds",
    Help:      "HTTP request duration",
    Labels:    []string{"method", "path"},
    Buckets:   []float64{0.01, 0.05, 0.1, 0.5, 1, 5},
}.Build()

// 使用 HistogramVec
histogram.Observe(0.15, "GET", "/api/users")
```

也可使用快捷函数 `metric.NewHistogramVec(name string, labels []string)`。

#### Summary（摘要）

```go
// 创建 SummaryVec（SummaryVecOpts 无 Objectives 字段，使用 Prometheus 默认分位数）
summary := metric.SummaryVecOpts{
    Namespace: "jupiter",
    Subsystem: "http",
    Name:      "request_duration_seconds",
    Help:      "HTTP request duration",
    Labels:    []string{"method", "path"},
}.Build()

// 使用 SummaryVec
summary.Observe(0.15, "GET", "/api/users")
```

说明：`metric` 包还预置了 `ServerHandleCounter`、`ServerHandleHistogram`、`ClientHandleCounter`、`LogLevelCounter` 等全局指标，详见 `pkg/core/metric/metric.go`。

## 自动进程管理 (AutoProc)

Jupiter 自动管理进程的 `GOMAXPROCS` 设置（不涉及 CPU 亲和性调整）。

### 功能

- 根据配置 `app.maxProc` 设置 GOMAXPROCS（当 `0 < maxProc < NumCPU` 时）
- 未配置时通过 `go.uber.org/automaxprocs/maxprocs` 按容器 cgroup CPU 限额自动设置 GOMAXPROCS
- 上述逻辑在 `conf.OnLoaded` 时执行

### 使用

```go
import (
    _ "github.com/weijinwen/jupiter/pkg/core/autoproc" // 自动导入以启用
)
```

`pkg/core/application` 已空白导入 `pkg/core/autoproc`，引入应用包后默认即生效。

## 常量定义 (Constant)

Jupiter 定义了各种常量，用于配置键名、模块名、环境变量名等。

### 配置键名

```go
// pkg/core/constant/config.go
var configPrefix = "jupiter"

func ConfigKey(key ...string) string {
    if configPrefix == "" {
        return strings.Join(key, ".")
    }
    return configPrefix + "." + strings.Join(key, ".")
}

func SetConfigPrefix(prefix string) { configPrefix = prefix }
func GetConfigPrefix() string       { return configPrefix }
```

说明：默认前缀为 `jupiter`，可通过 `SetConfigPrefix("")` 关闭前缀，或自定义为其他值；`xlog` 初始化时也使用 `GetConfigPrefix()` 拼配置键。

### 模块名

```go
// pkg/core/constant/module.go
type Module int

const (
    ModuleInvalid = Module(iota)

    ModuleClientGrpc
    ModuleClientResty
    ModuleClientRedis
    ModuleClientRocketMQ
    ModuleClientEtcd
    ModuleClientConsul
    ModuleClientKafka

    ModuleRegistryEtcd
    ModuleRegistryConsul

    _ // 原 ModuleStoreMongoDB，占位保持后续枚举值兼容
    ModuleStoreGorm
    ModuleStoreTableStore
    ModuleClusterRedis
    ModuleClientSearch
    ModuleStoreElasticsearch
)
```

### 环境变量

```go
// pkg/core/constant/env.go
const (
    EnvKeySentinelLogDir  = "SENTINEL_LOG_DIR"
    EnvKeySentinelAppName = "SENTINEL_APP_NAME"

    EnvAppName     = "APP_NAME"
    EnvAppID       = "APP_ID"
    EnvDeployment  = "APP_DEPLOYMENT"
    EnvAppLogDir   = "APP_LOG_DIR"
    EnvAppMode     = "APP_MODE"
    EnvAppRegion   = "APP_REGION"
    EnvAppZone     = "APP_ZONE"
    EnvAppHost     = "APP_HOST"
    EnvAppInstance = "APP_INSTANCE"
    EnvPOD_IP      = "POD_IP"
    EnvPOD_NAME    = "POD_NAME"
)
```

另外，源码中直接读取的 `JUPITER_*` 环境变量（不在 `constant/env.go` 中定义）：

- `JUPITER_CONFIG_WATCH`：`--watch` flag 的 `EnvVar`（`pkg/conf/init.go`）
- `JUPITER_APP_HOST`：应用默认 host（`pkg/core/application/runtime.go`，flag `--host` 优先）
- `JUPITER_MODE=dev`：启用开发模式（`pkg/util/xdebug/testing.go`）

## 最佳实践

### 1. 应用初始化顺序

```go
func main() {
    // 1. 创建应用
    app, err := application.New()
    if err != nil {
        panic(err)
    }

    // 2. 注册钩子
    app.RegisterHooks(hooks.Stage_BeforeRun, func() {
        // 初始化依赖
    })

    // 3. 注册服务器/Worker
    _ = app.Serve(httpServer)

    // 4. 运行应用（阻塞）
    if err := app.Run(); err != nil {
        panic(err)
    }
}
```

### 2. 优雅停机

```go
// 注册停止前钩子，释放资源
app.RegisterHooks(hooks.Stage_BeforeStop, func() {
    // 关闭数据库连接
    // 关闭 Redis 连接
    // 等待请求处理完成
})
```

### 3. 错误处理

```go
// 使用 xerror 封装错误（真实签名为 Wrap(err, message)）
wrapped := xerror.Wrap(err, "操作失败")
// 或使用 xerror.Internal("操作失败") 等语义化构造函数
```

## 下一步

- 了解 [配置系统](./config.md)
- 学习 [服务器组件](./servers.md)
- 探索 [客户端组件](./clients.md)
- 查看 [工具函数](./utils.md)
