# Jupiter 客户端组件

本文档介绍 Jupiter 框架中的各种客户端组件，包括 HTTP 客户端（resty）和 Redis 客户端，以及它们的使用方法和配置选项。

## 概述

Jupiter 框架提供了常用的客户端组件，用于与外部服务进行通信。这些客户端组件封装了连接管理、重试机制、指标与日志采集等功能，简化了与外部服务的交互。框架提供了统一的配置和接口，使开发者可以轻松地使用各种客户端组件。

## HTTP 客户端

### 基本使用

```go
import (
    "github.com/weijinwen/jupiter/pkg/client/resty"
)

// 创建 HTTP 客户端
client := resty.StdConfig("example").MustSingleton()

// GET 请求
resp, err := client.R().Get("https://api.example.com/users")
if err != nil {
    panic(err)
}
fmt.Printf("响应: %s\n", resp.String())

// POST 请求
resp, err = client.R().
    SetBody(map[string]interface{}{
        "name": "John",
        "age":  30,
    }).
    Post("https://api.example.com/users")
if err != nil {
    panic(err)
}
fmt.Printf("响应: %s\n", resp.String())
```

### 配置选项

```toml
# HTTP 客户端配置（注意：配置键需带 jupiter. 前缀；配置节缺失时 RawConfig 回落默认值，但 addr 为空会在 Build 时报错；仅配置格式解析失败时 RawConfig 会 panic）
[jupiter.resty.example]
# 目标服务地址（必填，为空时 Build 返回 "no addr found"）
addr = "https://api.example.com"
# 请求超时时间，默认 3000ms
timeout = "3000ms"
# 失败重试次数，默认 0（不重试；retryCount > 0 时才会触发重试）
retryCount = 0
# 失败重试间隔时间，默认 100ms
retryWaitTime = "100ms"
# 失败重试最大等待时间，默认 2000ms
retryMaxWaitTime = "2000ms"
# 收到响应后是否立即关闭连接
closeConnection = false
# 调试开关
debug = false
# 指标采集开关，默认开启
enableMetric = true
# 访问日志开关（日志 addr 自动剥离 query 参数，防止敏感查询参数落盘）
enableAccessLog = false
# 慢日志阈值，默认 500ms
slowThreshold = "500ms"

# 连接池与拨号超时配置
maxIdleConns = 100
maxIdleConnsPerHost = 100
maxConnsPerHost = 0
idleConnTimeout = "90s"
dialTimeout = "5s"
tlsHandshakeTimeout = "5s"

# TLS 与代理配置
tlsInsecureSkipVerify = false
tlsCACertFile = ""
tlsCertFile = ""
tlsKeyFile = ""
proxyURL = ""

# 重定向与重试策略
# 最大重定向次数，默认 0（不跟随重定向）
maxRedirects = 0
# 启用内置安全重试条件（仅对 GET/HEAD/OPTIONS/PUT/DELETE 在非上下文取消网络错误、429、5xx 时重试）
enableDefaultRetryCondition = false

# 认证配置（AuthToken 和 Username/Password 二选一，AuthToken 优先）
authScheme = "" # 留空按 resty 默认 Bearer，可设 "Token" 等
authToken = ""
username = ""
password = ""

# 默认请求头（认证字段必须放在父表下、headers 子表之前）
[jupiter.resty.example.headers]
Content-Type = "application/json"
Accept = "application/json"
```

`resty.StdConfig(name)` 通过 `constant.ConfigKey("resty." + name)` 拼接 `jupiter.` 前缀；配置节缺失时 `RawConfig` 忽略 `ErrInvalidKey` 回落默认值，仅格式解析失败时 panic。`Config.RetryCondition` 字段带有 `json:"-" toml:"-"`，不能通过配置文件设置，需要在调用 `MustSingleton()/MustBuild()` 之前赋值，或使用 `client.AddRetryCondition(...)`。同时提供链式扩展 `WithLogger`、`WithClientHook(func(*resty.Client))`；`RawConfig` 日志与开发模式打印会自动脱敏 `authToken`、`password`、`proxyURL` 密码及敏感请求头。

说明：
- `maxRedirects` 默认 `0`，保持 `resty.NoRedirectPolicy()`（不自动跟随重定向）；大于 `0` 时使用 `resty.FlexibleRedirectPolicy(maxRedirects)`。
- `registerHooks` 会固定挂载 `OnBeforeRequest`（记录请求起始时间）、`OnError`（记录指标 Counter/Histogram 与错误日志，指标 `code` 标签为 `"error"`）、`OnAfterResponse`（记录指标 Counter/Histogram、访问日志与慢日志，指标 `code` 标签保持 `r.Status()` 兼容）。
- 访问日志与慢日志会自动剥离 URL 中的 query string（`?` 及其后部分）。
- `Singleton()` 使用 double-checked locking 并在 `hooks.Stage_AfterStop` 注册 `CloseIdleConnections()`。

### 请求和响应处理

```go
// 设置请求头
client.R().SetHeader("Content-Type", "application/json")

// 设置查询参数
client.R().SetQueryParam("page", "1").SetQueryParam("size", "10")

// 设置表单数据
client.R().SetFormData(map[string]string{
    "username": "john",
    "password": "password",
})

// 设置文件
client.R().SetFile("file", "./example.txt")

// 解析响应
var user User
resp, err := client.R().SetResult(&user).Get("https://api.example.com/users/1")
if err != nil {
    panic(err)
}
fmt.Printf("状态码: %d, 用户: %s\n", resp.StatusCode(), user.Name)
```

### 重试配置

```go
import (
    restyclient "github.com/go-resty/resty/v2"

    "github.com/weijinwen/jupiter/pkg/client/resty"
)

// 创建客户端（retryCount 需大于 0，重试条件才会生效）
config := resty.StdConfig("example")
config.RetryCount = 3
config.RetryCondition = func(r *restyclient.Response, err error) bool {
    // 返回 true 表示需要重试
    return err != nil || r.StatusCode() >= 500
}
client := config.MustSingleton()

// 也可以在构建后追加重试条件
client.AddRetryCondition(func(r *restyclient.Response, err error) bool {
    return r.StatusCode() >= 500
})
```

## Redis 客户端

### 基本使用

```go
import (
    "github.com/weijinwen/jupiter/pkg/client/redis"
)

// 创建 Redis 客户端
client := redis.StdConfig("default").MustSingleton()

// 字符串操作
err := client.Set(context.Background(), "key", "value", 10*time.Minute).Err()
if err != nil {
    panic(err)
}
value, err := client.Get(context.Background(), "key").Result()
if err != nil {
    panic(err)
}
fmt.Printf("值: %s\n", value)

// 哈希操作
err = client.HSet(context.Background(), "user:1", "name", "John", "age", 30).Err()
if err != nil {
    panic(err)
}
name, err := client.HGet(context.Background(), "user:1", "name").Result()
if err != nil {
    panic(err)
}
fmt.Printf("用户名: %s\n", name)
```

### 配置选项

```toml
# Redis 客户端配置（注意：配置键需带 jupiter. 前缀；配置节缺失时 RawConfig 忽略 ErrInvalidKey 回落默认值，仅格式解析失败时 panic）
[jupiter.redis.default]
# 连接地址（支持单机、哨兵及集群模式）
addr = ["localhost:6379"]
# 用户名（Redis 6.0+ ACL）
username = ""
# 密码
password = ""
# 数据库编号，默认 0
db = 0
# 连接池大小（每个节点），默认 200
poolSize = 200
# 最小空闲连接数，默认 20
minIdleConns = 20
# 高级连接池配置
maxIdleConns = 0
maxActiveConns = 0
poolTimeout = "0s"
connMaxLifetime = "0s"
# 客户端名与协议版本（2/3）
clientName = ""
protocol = 0
# 重试次数：未配置时字段为 0，go-redis 按默认 3 次重试处理；-1 表示不重试
maxRetries = 3
# 连接超时时间，默认 3s
dialTimeout = "3s"
# 读取超时时间，默认 1s
readTimeout = "1s"
# 写入超时时间，默认 1s
writeTimeout = "1s"
# 空闲连接超时时间，默认 60s（已传入 go-redis 的 ConnMaxIdleTime）
idleTimeout = "60s"

# Sentinel 哨兵模式（masterName 非空时启用 FailoverClient）
masterName = ""
sentinelUsername = ""
sentinelPassword = ""

# 集群模式扩展
isClusterMode = false
readOnly = false
routeByLatency = false
routeRandomly = false
maxRedirects = 0

# TLS 配置
enableTLS = false
tlsCACertFile = ""
tlsCertFile = ""
tlsKeyFile = ""
tlsInsecureSkipVerify = false

# 调试开关
debug = false
# 慢日志阈值（请求耗时超过此值会被记录）
slowThreshold = "0s"
# 指标采集开关（pipeline 耗时指标使用固定 method="PIPELINE" 标签避免基数爆炸）
enableMetric = false
# 访问日志开关（AUTH/HELLO 密码自动脱敏，超长参数/响应自动截断）
enableAccessLog = false
# 连接失败时的错误级别：panic 或 error（源码字段 OnDialError 的 toml/json 标签均为 level）
level = "error"

# 分布式锁配置
# 锁默认过期时间，默认 30s
lockDefaultExpiration = "30s"
# 锁默认重试间隔，默认 100ms
lockDefaultRetryDelay = "100ms"
# 锁默认最大重试次数，-1 表示无限重试
lockDefaultMaxRetries = -1
# 锁默认获取超时时间，0 表示不超时
lockDefaultTimeout = "0s"
```

`redis.StdConfig(name)` 通过 `constant.ConfigKey("redis", name)` 拼接 `jupiter.` 前缀；配置节缺失时 `RawConfig` 忽略 `ErrInvalidKey` 回落默认值，仅格式解析失败时 panic。`RawConfig` 与 `Build` 开发模式日志会自动脱敏 `password` 与 `sentinelPassword`。客户端提供链式扩展 `WithLogger`、`WithOptions(func(*redis.UniversalOptions))`，通过 `Build() (*Client, error)`、`MustBuild()`、`Singleton()`（并发安全并在 `Stage_AfterStop` 注册 `Close()`）、`MustSingleton()` 或 `NewRedis(name)` 创建。

常用增强辅助方法：
- `GetJSONAs[T](ctx, client, key)`：泛型读取 JSON。
- `GetOrSetJSON[T](ctx, client, key, expiration, loader)`：Cache-Aside，仅在 `redis.Nil` 时调用 `loader` 并尝试回填缓存。
- `client.ScanKeys(ctx, pattern, batchSize)`：非阻塞 `SCAN` 遍历键（Cluster 模式遍历全部主节点并去重）。
- `client.DelByPrefix(ctx, prefix, batchSize)`：按非空前缀分批 `UNLINK` 删除（Cluster 模式按 Pipeline 单 key 避免 `CROSSSLOT`）。
- `client.HGetAllStruct(ctx, key, &dest)`：将 Hash 扫描到结构体指针。

### 使用示例

```go
// 从配置创建客户端
client := redis.StdConfig("default").MustSingleton()

// 使用快速创建函数
client2 := redis.NewRedis("default")

// 分布式锁操作
lock := client.NewDistributedLock("my-resource", &redis.LockOptions{
    Expiration: 30 * time.Second,
    RetryDelay: 100 * time.Millisecond,
})

// 获取锁
ctx := context.Background()
err := lock.Lock(ctx)
if err != nil {
    panic(err)
}
defer lock.Unlock(ctx)

// 也可以直接使用封装好的 WithLock / TryWithLock 自动加锁与释放
err = client.WithLock(ctx, "my-resource", func() error {
    // 临界区逻辑
    return nil
})
```

`DistributedLock` 接口方法：`Lock(ctx)`（阻塞直到获取成功或上下文取消；等待重试期间不阻塞并发 `IsLocked()`）、`TryLock(ctx) (bool, error)`（非阻塞）、`Unlock(ctx)`、`Renew(ctx, expiration)`、`TTL(ctx) (time.Duration, error)`、`IsLocked()`。未持有或锁已过期时 `Unlock`/`Renew`/`TTL` 返回 `ErrLockNotHeld`。

`Lock`/`TryLock` 成功后会在后台自动续约（默认间隔为过期时间的 1/3，支持短过期时间；遇临时网络错误会退避重试，遇 `ErrLockNotHeld` 停止续约并最多触发一次 `OnLockLost`）。`LockOptions` 零值 `MaxRetries`/`Timeout` 不会覆盖全局配置，如需禁用重试请显式设置 `DisableRetry: true`，如需关闭自动续约请设置 `DisableAutoRenew: true`。推荐使用 `WithLockContext(ctx, key, func(lockCtx context.Context) error { ... }, opts...)`，在锁丢失时自动取消 `lockCtx` 通知业务中止。

### 分布式锁配置

```toml
[jupiter.redis.default]
# 分布式锁默认过期时间
lockDefaultExpiration = "30s"
# 分布式锁重试间隔
lockDefaultRetryDelay = "100ms"
# 分布式锁最大重试次数，-1 表示无限重试
lockDefaultMaxRetries = -1
# 分布式锁获取超时时间，0 表示不超时
lockDefaultTimeout = "0s"
```

### 事务

```go
ctx := context.Background()

// 使用事务
pipe := client.TxPipeline()
pipe.Incr(ctx, "counter")
pipe.Expire(ctx, "counter", time.Hour)
_, err := pipe.Exec(ctx)
if err != nil {
    panic(err)
}
```

## 客户端最佳实践

### 1. 连接池配置

合理配置连接池大小：

```go
// 从 DefaultConfig 起步修改 Config 字段，再构建客户端
cfg := redis.DefaultConfig()
cfg.Addr = []string{"localhost:6379"}
cfg.PoolSize = 100              // 连接池大小
cfg.MinIdleConns = 10           // 最小空闲连接
cfg.MaxRetries = 3              // 最大重试次数
cfg.DialTimeout = 5 * time.Second  // 连接超时
cfg.ReadTimeout = 3 * time.Second  // 读取超时
cfg.WriteTimeout = 3 * time.Second // 写入超时

client, err := cfg.Build()
if err != nil {
    panic(err)
}
```

### 2. 超时设置

设置合理的超时时间：

```go
// 设置请求超时
ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()

value, err := client.Get(ctx, "user:1").Result()
if err != nil {
    panic(err)
}
fmt.Println(value)
```

### 3. 错误处理

统一错误处理：

```go
// 定义错误处理函数（xerror 无错误码参数：New(message) / Wrap(err, message)）
func handleHTTPError(err error) error {
    if err == nil {
        return nil
    }

    // 根据错误类型进行处理
    if errors.Is(err, context.DeadlineExceeded) {
        return xerror.New("请求超时")
    }

    return xerror.Wrap(err, "调用服务失败")
}

// 使用错误处理函数
httpClient := resty.StdConfig("example").MustSingleton()
resp, err := httpClient.R().Get("https://api.example.com/users/1")
if err != nil {
    return handleHTTPError(err)
}
```

### 4. 资源管理

正确管理客户端资源：

```go
// 创建客户端（Build 返回 (*Client, error)）
client, err := redis.StdConfig("default").Build()
if err != nil {
    panic(err)
}

// 使用客户端
defer client.Close()

// 使用客户端进行操作（命令需要传入 context）
err = client.Set(context.Background(), "key", "value", 10*time.Minute).Err()
if err != nil {
    panic(err)
}
```

## 总结

Jupiter 框架提供了丰富的客户端组件，支持多种协议和服务。通过统一的配置和接口，简化了与外部服务的交互。合理使用这些客户端组件，可以构建高性能、高可用的微服务应用。

## 下一步

- 了解 [存储组件](./stores.md)
- 学习 [缓存组件](./caches.md)
- 探索 [日志组件](./xlog.md)
- 查看 [配置系统](./config.md)