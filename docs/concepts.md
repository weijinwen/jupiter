# Jupiter 核心概念

本文档介绍 Jupiter 微服务框架的核心概念、架构设计和设计原则，帮助开发者理解框架的基本理念和使用方式。

## 概述

Jupiter 是一个企业级微服务框架，基于 Go 1.27.0 开发，提供了完整的微服务开发解决方案。框架遵循"约定优于配置"的设计理念，通过合理的默认配置和灵活的扩展机制，帮助开发者快速构建高性能、高可用的微服务应用。

## 架构设计

### 整体架构

Jupiter 框架采用分层架构设计，从上到下分为以下几个层次：

```
┌─────────────────────────────────────────────────────────┐
│                    应用层 (Application)                    │
├─────────────────────────────────────────────────────────┤
│                    服务层 (Service)                       │
├─────────────────────────────────────────────────────────┤
│                  组件层 (Component)                       │
├─────────────────────────────────────────────────────────┤
│                   核心层 (Core)                          │
└─────────────────────────────────────────────────────────┘
```

- **应用层**：开发者编写的业务代码，包括 HTTP 处理器、业务逻辑等
- **服务层**：框架提供的服务器实现，包括 `xgin`（Gin）、`xhertz`（Hertz）与 `governor`（治理接口）
- **组件层**：各种功能组件，如数据库、缓存、客户端、worker 等
- **核心层**：框架核心功能，包括配置管理、日志、监控指标、生命周期管理等

### 核心组件

Jupiter 框架由以下核心组件构成：

```mermaid
graph TB
    A[Application] --> B[Server]
    A --> C[Client]
    A --> D[Store]
    A --> E[Cache]
    A --> F[Worker]
    
    B --> G[xgin/xhertz/governor]
    C --> H[redis/resty]
    D --> I[gorm/mongox/meilisearch/elasticsearch]
    E --> J[xfreecache/xgolanglru]
    
    L[Core] --> M[Config]
    L --> O[Logger]
    L --> P[Metric]
    
    B --> L
    C --> L
    D --> L
    E --> L
    F --> L
```

## 设计原则

### 1. 约定优于配置

Jupiter 框架通过合理的默认配置，减少开发者的配置工作：

```go
// 使用默认配置创建服务器
ginServer := xgin.DefaultConfig().MustBuild()

// 使用配置创建数据库连接（配置键为 jupiter.database.mysql）
db := gorm.StdConfig("mysql").MustBuild()
```

### 2. 组件化设计

框架采用组件化设计，各组件职责单一，可以独立使用：

```go
// 只使用日志组件
logger := xlog.Jupiter()
logger.Info("Hello, Jupiter!")

// 只使用配置组件（也可通过 --config=config.toml 在启动时自动加载）
f, err := os.Open("config.toml")
if err == nil {
    defer f.Close()
    _ = conf.LoadFromReader(f, toml.Unmarshal)
}
```

### 3. 依赖注入

框架本身不内置容器，推荐在业务侧手动构造依赖：

```go
import gormio "gorm.io/gorm"

// 通过构造函数注入依赖
type UserService struct {
    db    *gormio.DB
    cache *cache.Cache[string, any]
}

func NewUserService(db *gormio.DB, localCache *cache.Cache[string, any]) *UserService {
    return &UserService{
        db:    db,
        cache: localCache,
    }
}
```

### 4. 生命周期管理

框架提供完整的生命周期管理，确保资源的正确初始化和释放：

```go
app, err := jupiter.New()
if err != nil {
    panic(err)
}
app.Serve(ginServer)
app.RegisterWorker("example", func(ctx context.Context) error {
    return nil
})

// 启动应用，自动管理所有组件的生命周期
if err := app.Run(); err != nil {
    panic(err)
}
```

## 核心概念

### 应用 (Application)

应用是 Jupiter 框架的顶层概念，代表一个完整的微服务实例。应用负责管理所有组件的生命周期，并提供统一的启动和关闭机制。

```go
// 创建应用（配置文件通过命令行 --config=config.toml 加载）
app, err := jupiter.New()
if err != nil {
    panic(err)
}

// 注册服务器
app.Serve(ginServer)

// 启动应用
if err := app.Run(); err != nil {
    panic(err)
}
```

### 服务器 (Server)

服务器是应用的网络入口，负责处理客户端请求。Jupiter 内置三种服务器实现：

- **xgin**：基于 Gin 的 HTTP 服务器
- **xhertz**：基于 Hertz 的 HTTP 服务器
- **governor**：提供管理接口（`/metrics`、`/configs`、pprof 等）

```go
// 创建 Gin 服务器
ginServer := xgin.DefaultConfig().
    WithHost("0.0.0.0").
    WithPort(8080).
    MustBuild()

// 注册路由
ginServer.GET("/health", func(c *gin.Context) {
    c.JSON(200, gin.H{"status": "ok"})
})

// 将服务器注册到应用
app.Serve(ginServer)
```

### 客户端 (Client)

客户端是应用访问外部服务的组件，目前内置 Redis 与 Resty HTTP 客户端：

```go
// 创建 Redis 客户端（配置键 jupiter.redis.default）
redisClient := redis.StdConfig("default").MustSingleton()

// 创建 Resty HTTP 客户端（配置键 jupiter.resty.default）
restyClient := resty.StdConfig("default").MustSingleton()
```

### 存储 (Store)

存储组件提供数据持久化能力，支持多种数据库与搜索引擎：

```go
// 使用 GORM 连接 MySQL（配置键 jupiter.database.mysql）
db := gorm.StdConfig("mysql").MustBuild()

// 使用 MongoDB（配置键 jupiter.mongo.mongo）
mongoClient := mongox.StdConfig("mongo").Build()

// 使用 MeiliSearch（配置键 jupiter.search.default）
searchClient := meilisearch.StdConfig("default").MustSingleton()

// 使用 Elasticsearch（配置键 jupiter.es.default）
esClient := elasticsearch.StdConfig("default").MustSingleton()
```

### 缓存 (Cache)

缓存组件提供内存缓存能力，支持多种缓存实现：

```go
// 使用 FreeCache
cfg := xfreecache.DefaultConfig()
cfg.Size = 100 * 1024 * 1024 // 100MB，最小 512KB
localCache := cfg.Build()

// 使用泛型 LRU Cache（配置键 jupiter.xgolanglru.default）
lruCache := xgolanglru.New[string, any](&xgolanglru.Config{
    Size:   1000,
    Expire: 2 * time.Minute,
})
```

### Worker 命令

Worker 组件用于注册并执行命令（如初始化数据、迁移脚本），支持一次性命令行执行与常驻内存的 cron 定时调度，并非异步任务队列：

```go
// 注册函数命令
worker.RegisterFunc("seed-user", func(ctx context.Context) error {
    // 执行初始化逻辑
    return nil
})

// 启动时通过命令行执行：
// go run main.go --config=config.toml --cmd=seed-user --cmd-timeout=10m
```

开启 `[jupiter.cron.worker]` 的 `enable = true` 后，已注册命令可按 `tasks.<命令名>.spec` 配置在 `Application.Run()` 中常驻调度，详见 [Worker 命令执行](./worker.md#常驻内存调度)。

## 配置系统

Jupiter 框架提供统一的配置系统，支持多种数据源和格式：

### 配置结构

配置采用 TOML 表头映射为点分键的扁平结构（如 `[jupiter.server.http]` 映射为 `jupiter.server.http.port`）；框架不会自动按环境合并配置，多环境差异需由业务自行处理，或通过 `--envPrefix`（默认 `APP_`）载入环境变量：

```toml
[jupiter.server.http]
host = "0.0.0.0"
port = 8080

[jupiter.database.default]
dsn = "user:pass@tcp(localhost:3306)/dbname?charset=utf8mb4&parseTime=True&loc=Local"
```

### 配置加载

配置可以通过以下方式加载（不支持 etcd 等远端配置中心）：

```go
// 1. 启动时传入 --config=config.toml（按扩展名选择 TOML/YAML/JSON 解析器）
// 2. 或手动从 Reader/DataSource 加载：
f, err := os.Open("config.toml")
if err != nil {
    panic(err)
}
defer f.Close()
if err := conf.LoadFromReader(f, toml.Unmarshal); err != nil {
    panic(err)
}
// 也支持 conf.LoadFromDataSource(ds, unmarshaller)，如 file://、http(s):// 数据源
```

## 错误处理

Jupiter 的 `pkg/util/xerror` 提供带堆栈和上下文的错误封装：

```go
// 创建错误
err := xerror.InvalidInput("username", "用户名不能为空")

// 添加上下文信息
err = xerror.Wrap(err, "注册失败")

// 判断错误类型
if xerror.IsInvalidInput(err) {
    // 处理参数错误
}
```

## 日志系统

Jupiter 框架提供结构化日志系统：

```go
// 获取日志器
logger := xlog.Jupiter()

// 记录日志
logger.Info("处理请求",
    xlog.String("method", "GET"),
    xlog.String("path", "/api/users"),
    xlog.Duration("cost", time.Since(start)),
)
```

## 监控指标

Jupiter 集成 Prometheus 指标组件（Vec 形式，需按标签传值）；当前未内置链路追踪：

```go
// 记录指标
counter := metric.CounterVecOpts{
    Namespace: "jupiter",
    Subsystem: "http",
    Name:      "requests_total",
    Help:      "HTTP 请求数",
    Labels:    []string{"method", "path"},
}.Build()
counter.Inc("GET", "/api/users")

// 记录直方图
histogram := metric.HistogramVecOpts{
    Namespace: "jupiter",
    Subsystem: "http",
    Name:      "request_duration_seconds",
    Help:      "请求耗时",
    Labels:    []string{"method"},
    Buckets:   []float64{0.01, 0.05, 0.1, 0.5, 1},
}.Build()
start := time.Now()
histogram.Observe(time.Since(start).Seconds(), "GET")
```

## 总结

Jupiter 框架通过合理的架构设计和丰富的功能组件，为微服务开发提供了完整的解决方案。理解这些核心概念，有助于更好地使用框架，构建高质量的微服务应用。

## 下一步

- 了解 [配置系统](./config.md)
- 学习 [服务器组件](./servers.md)
- 探索 [客户端组件](./clients.md)
- 查看 [存储组件](./stores.md)
