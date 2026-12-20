# Jupiter 服务器组件

本文档详细介绍 Jupiter 框架中的各种服务器组件，包括 HTTP 服务器和管理服务器等，以及它们的使用方法和配置选项。

## 概述

Jupiter 框架提供了多种服务器实现，支持不同的协议和框架。服务器组件是微服务应用的网络入口，负责处理客户端请求，并返回响应。框架提供了统一的接口和配置方式，简化了服务器的创建和管理。

## HTTP 服务器

### Gin 服务器 (xgin)

Gin 是一个高性能的 HTTP Web 框架，Jupiter 对其进行了封装，提供了开箱即用的配置和功能。

#### 基本使用

```go
// 创建 Gin 服务器
ginServer := xgin.StdConfig("http").MustBuild()

// 注册路由
ginServer.GET("/health", func(c *gin.Context) {
    c.JSON(200, gin.H{"status": "ok"})
})

// 将服务器注册到应用
app.Serve(ginServer)
```

#### 配置选项

```toml
# Gin 服务器配置（注意：配置键需带 jupiter. 前缀，写成 [server.http] 不会生效）
[jupiter.server.http]
host = "0.0.0.0"
port = 8080
mode = "release"                      # debug, release, test
disableMetric = false
slowQueryThresholdInMilli = 500
serviceAddress = ""                   # 非空时覆盖 Info().Address 中的监听地址

# 超时控制（0 表示不限制；readHeaderTimeout 为 0 时优先回落 readTimeout，两者皆为 0 时默认 5s 防 Slowloris）
readHeaderTimeout = "5s"
readTimeout = "30s"
writeTimeout = "30s"
idleTimeout = "60s"

# TLS：certFile 与 keyFile 任一非空即启用 HTTPS，需成对配置；在 MustBuild() 构建期先校验（最低 TLS 1.2）再监听，失败 panic 且不泄漏端口
certFile = ""
keyFile = ""

# 优雅停止排空超时（0 表示沿用调用方传入 ctx 的期限）
shutdownTimeout = "5s"

# CORS 默认不启用；需显式配置 allowOrigins/allowOriginFunc 或 allowAllOrigins=true 才会挂载中间件
disableCORS = false
[jupiter.server.http.cors]
allowAllOrigins = false
# allowOrigins = ["https://example.com"]
allowMethods = ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"]
allowHeaders = ["Origin", "Content-Length", "Content-Type", "Authorization", "X-Requested-With", "AID"]
exposeHeaders = ["Content-Length"]
allowCredentials = false
maxAge = "12h"
```

配置键由 `xgin.StdConfig("http")` 经 `constant.ConfigKey` 自动拼接 `jupiter.` 前缀；缺少前缀时配置不会命中，服务器会回落默认值。

xgin 默认不挂载 CORS 中间件（`allowAllOrigins = false` 且 `allowOrigins` 为空）。需要跨域时在 `[jupiter.server.http.cors]` 中显式配置 `allowOrigins`、`allowOriginFunc` 或 `allowAllOrigins = true`；三者均未配置时会跳过 CORS 中间件（`disableCORS = true` 可强制关闭）。

`serviceAddress` 非空时覆盖 `Info().Address` 对外服务地址；为空时返回 listener 实际监听地址。

Prometheus 指标采集会对请求头 `AID` 做长度（≤64）与合法字符（`[a-zA-Z0-9._-]`）校验，非法或超长归类为 `"invalid"`；非标准 HTTP Method 归类为 `"OTHER"`，防止高基数攻击。

xgin 的 access/recover 日志通过 jupiter `xlog` 输出；同时构建服务器时会接管 `gin.DefaultWriter` 与 `gin.DefaultErrorWriter`，使 Gin 自身的 debug/warning/error 输出也进入 jupiter 日志管道。

#### WebSocket

xgin 内置基于 gorilla/websocket 的升级封装，`WebSocketOptions` 创建升级器后经 `Server.Upgrade` 注册路由：

```go
ginServer := xgin.StdConfig("http").MustBuild()

ws := xgin.WebSocketOptions("/ws", func(conn xgin.WebSocketConn, err error) {
    if err != nil {
        return
    }
    for {
        msgType, msg, readErr := conn.ReadMessage()
        if readErr != nil {
            return
        }
        conn.WriteMessage(msgType, msg) // echo
    }
})
ginServer.Upgrade(ws)
```

升级器即 gorilla 的 `*websocket.Upgrader`，可直接设置 `CheckOrigin`、`Subprotocols`、`EnableCompression` 等字段控制握手行为。默认配置 `HandshakeTimeout = 10s` 与 `ReadLimit = 1 MiB`（`ReadLimit < 0` 表示不限制）。

#### return 风格 handler（H 包装器）

原生注册方式不变；需要用 `return` 直接返回响应时，用 `xgin.H` 包装 handler：

```go
// 形态一：H 嵌套，handler 用 return 直接返回
func OfficialCheck(c *gin.Context) xgin.String {
    return xgin.NewString(200, "测试")
}
ginServer.GET("/official", xgin.H(OfficialCheck))
ginServer.GET("/menu/my", xgin.H(adminHandler.MenuMy))

// 形态二：原生写法，直接注册（不经过 H）
func OfficialCheck(c *gin.Context) {
    c.String(200, "测试")
}

ginServer.GET("/official", OfficialCheck)
```

内置响应类型（定义于 `xgin` 包内）：`xgin.String`/`JSON`，经 `NewString`/`NewJSON` 构造。自定义响应类型只需实现 `Render(c *gin.Context)`（`xgin.Renderable` 接口）即可被 `H` 接纳，无需修改包装器。

### Hertz 服务器 (xhertz)

Hertz 是 CloudWeGo 的高性能 HTTP 框架，Jupiter 对其进行了与 xgin 一致的封装。xhertz 在 `MustBuild()` 中自行 `net.Listen` 创建 listener，并始终通过 `hzserver.WithListener(listener)` 搭配 `standard.NewTransporter` 运行（不使用 netpoll 传输层）。

#### 基本使用

```go
hertzServer := xhertz.StdConfig("hertz").MustBuild()

hertzServer.GET("/health", func(ctx context.Context, rc *app.RequestContext) {
    rc.SetStatusCode(consts.StatusOK)
})

// 将服务器注册到应用
app.Serve(hertzServer)
```

注意：xhertz 与 xgin 一样在 `MustBuild()` 构建期完成端口监听；端口被占用时会在构建阶段直接 panic（`newServer` 内 `log.Panic`），部署时需确保端口可用。Hertz 引擎日志（路由注册、启停、异常等）已通过 `hlog.FullLogger` 适配器接入 jupiter 日志管道：构建服务器时自动调用 `hlog.SetLogger`，将 `xlog.Jupiter().With(xlog.FieldMod("server.hertz"))` 作为 hlog 实现。因此引擎日志与业务日志统一走 jupiter 的级别控制与切割采集，hlog 原生的控制台输出与 `SetOutput` 不再生效；zap 无 Trace/Notice 级别，分别映射为 Debug/Info。

#### 配置选项

```toml
# Hertz 服务器配置（注意：配置键需带 jupiter. 前缀，写成 [server.hertz] 不会生效）
[jupiter.server.hertz]
host = "0.0.0.0"
port = 9092
mode = "release"                       # debug 映射为 hlog.Debug，其余值（release / test 等）映射为 hlog.Info
disableMetric = false
slowQueryThresholdInMilli = 500
serviceAddress = ""                   # 非空时覆盖 Info().Address 中的监听地址

# 超时控制（0 表示不限制；Hertz 无独立的读 header 超时）
readTimeout = "30s"
writeTimeout = "30s"
idleTimeout = "60s"

# TLS：certFile 与 keyFile 任一非空即启用 HTTPS，需成对配置；在 MustBuild() 构建期先校验（最低 TLS 1.2）再监听，失败 panic 且不泄漏端口
certFile = ""
keyFile = ""

# 优雅停止排空超时（0 表示沿用 Hertz 默认 5s）
shutdownTimeout = "5s"

# CORS 默认不启用；需显式配置 allowOrigins/allowOriginFunc 或 allowAllOrigins=true 才会挂载中间件
disableCORS = false
[jupiter.server.hertz.cors]
allowAllOrigins = false
# allowOrigins = ["https://example.com"]
allowMethods = ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"]
allowHeaders = ["Origin", "Content-Length", "Content-Type", "Authorization", "X-Requested-With", "AID"]
exposeHeaders = ["Content-Length"]
allowCredentials = false
maxAge = "12h"
```

配置键由 `xhertz.StdConfig("hertz")` 自动拼接 `jupiter.` 前缀；缺少前缀时配置不会命中，服务器会回落默认值。

xhertz 默认不挂载 CORS 中间件（`allowAllOrigins = false` 且 `allowOrigins` 为空）。需要跨域时在 `[jupiter.server.hertz.cors]` 中显式配置 `allowOrigins`、`allowOriginFunc` 或 `allowAllOrigins = true`；三者均未配置时会跳过 CORS 中间件（`disableCORS = true` 可强制关闭）。

`serviceAddress` 非空时覆盖 `Info().Address` 对外服务地址；为空时返回 listener 实际监听地址。

Prometheus 指标采集同样对 `AID` 请求头（≤64、仅允许 `[a-zA-Z0-9._-]`，否则 `"invalid"`）及非标准 HTTP Method（归类 `"OTHER"`）做了收敛保护。

#### WebSocket

xhertz 内置基于 hertz-contrib/websocket 的升级封装，用法与 xgin 对齐：

```go
hertzServer := xhertz.StdConfig("hertz").MustBuild()

ws := xhertz.WebSocketOptions("/ws", func(conn xhertz.WebSocketConn, err error) {
    if err != nil {
        return
    }
    for {
        msgType, msg, readErr := conn.ReadMessage()
        if readErr != nil {
            return
        }
        conn.WriteMessage(msgType, msg) // echo
    }
})
hertzServer.Upgrade(ws)
```

`WebSocketConn` 即 hertz-contrib/websocket 的 `*Conn`（方法集与 gorilla 兼容）；升级器为 `*HertzUpgrader`，可设置 `CheckOrigin`、`Subprotocols`、`EnableCompression` 等字段。默认配置 `HandshakeTimeout = 10s` 与 `ReadLimit = 1 MiB`（`ReadLimit < 0` 表示不限制）。

注意：xhertz 始终使用 standard 传输层，构建期会拷贝配置快照（不修改调用方入参 `config.Port`），`port = 0` 时监听随机端口并可通过 `Info().Address` 获取实际地址。

#### return 风格 handler（H 包装器）

与 xgin 的 `H` 用法对齐，handler 用 `return` 直接返回响应：

```go
// 形态一：H 嵌套
func OfficialCheck(ctx context.Context, rc *app.RequestContext) xhertz.String {
    return xhertz.NewString(200, "测试")
}
hertzServer.GET("/official", xhertz.H(OfficialCheck))
hertzServer.GET("/menu/my", xhertz.H(adminHandler.MenuMy))

// 形态二：原生写法，直接注册（不经过 H）
hertzServer.GET("/official", func(ctx context.Context, rc *app.RequestContext) {
    rc.String(200, "测试")
})
```

内置响应类型（定义于 `xhertz` 包内）：`xhertz.String`/`JSON`，构造器与 xgin 同名。自定义响应类型只需实现 `Render(ctx, *app.RequestContext)`（`xhertz.Renderable` 接口）即可被 `H` 接纳。

## 管理服务器

### Governor 服务器

Governor 服务器提供管理接口，包括健康检查、配置管理、指标查看等功能。

#### 基本使用

```go
import (
    "github.com/weijinwen/jupiter/pkg/server/governor"
)

// 创建 Governor 服务器（governor 只有 Build()，没有 MustBuild()）
govServer := governor.StdConfig("governor").Build()

// 将服务器注册到应用
app.Serve(govServer)
```

#### 配置选项

```toml
# Governor 服务器配置（注意：配置键需带 jupiter. 前缀）
[jupiter.server.governor]
# 服务主机地址，默认优先 --host flag，未设置时为 127.0.0.1
host = "127.0.0.1"
# 服务端口，默认 9093
port = 9093
# 监听网络类型，默认 tcp4，可按需改为 tcp/tcp6 等
network = "tcp4"
# 是否启用：false 时 Build 仍返回 server，但 Serve 直接返回 nil，不创建 listener
enable = true
# 是否注册到服务注册中心字段（当前预留，尚未生效）
isRegistry = false
# 对外服务地址；非空时覆盖 Info().Address 中的监听地址
serviceAddress = ""
# 敏感接口鉴权 Token；为空时回退读取环境变量 JUPITER_GOVERNOR_AUTH_TOKEN
authToken = ""
```

#### 配置说明

| 配置项 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `host` | string | `--host` flag 值；未设置时为 `127.0.0.1` | 服务主机地址（默认仅监听本机） |
| `port` | int | 9093 | 服务端口，支持 0 由系统分配 |
| `network` | string | "tcp4" | 传给 `net.Listen` 的网络类型 |
| `enable` | bool | true | false 时不监听端口，`Serve()`/`Stop()` 直接返回 nil |
| `isRegistry` | bool | false | 当前仅保留字段，未参与运行逻辑 |
| `serviceAddress` | string | "" | 非空时覆盖 `Info().Address` 对外地址 |
| `authToken` | string | 环境变量 `JUPITER_GOVERNOR_AUTH_TOKEN` | 敏感接口 Bearer Token；未配置时回退为本机回环校验 |

`http.Server` 内置超时：`ReadHeaderTimeout=5s`、`ReadTimeout=10s`、`WriteTimeout=10s`、`IdleTimeout=60s`。

#### 内置接口

Governor 服务器通过 `governor.HandleFunc` 注册在自定义的 `governor.DefaultServeMux` 上，包含以下接口：

- `/health`: 健康检查，返回 `SUCCESS`（已注册到 `DefaultServeMux`）
- `/configs`: 查看当前配置（支持 pretty=true 格式化）
- `/debug/config`: 调试配置信息
- `/debug/env`: 查看环境变量
- `/build/info`: 查看构建信息（应用名称、版本、构建时间等）
- `/debug/stats`: 查看运行时统计信息（支持 pretty=true 格式化；结果缓存 1 秒）
- `/metrics`: Prometheus 指标采集
- `/routes`: 列出已注册的治理路由
- `/worker/` 下的[任务管理端点](./worker.md#governor-管理端点)提供任务详情、配置变更审计（`GET /worker/tasks/changes`）、实例心跳、运行列表、跨实例取消和实时日志、失败重试及执行统计。
- `/modInfo`: 查看 Go 构建模块信息（支持 pretty=true 格式化）
- `/debug/pprof/`、`/debug/pprof/cmdline`、`/debug/pprof/profile`、`/debug/pprof/symbol`、`/debug/pprof/trace`: pprof 性能分析
- `/debug/redis/stats`: 查看 Redis 连接池统计（由 `pkg/client/redis` 包自动注册）

#### 鉴权与安全

鉴权中间件采用**白名单模型**：先对请求路径做 `path.Clean` 规范化，仅 `/health` 公开，其余全部治理端点（含 `/configs`、`/debug/config`、`/debug/env`、`/debug/stats`、`/routes`、`/modInfo`、`/build/info`、`/metrics` 以及 `/debug/pprof/`、`/worker/` 前缀下的所有路径）均受保护。

- 配置了 `authToken`（或环境变量 `JUPITER_GOVERNOR_AUTH_TOKEN`）时，要求请求头 `Authorization: Bearer <token>`，校验失败返回 `401`。
- 未配置 Token 时，仅允许来自本机回环地址（`127.0.0.1`/`::1`）的请求，否则返回 `403`。
- `/configs`、`/debug/config` 与 `/debug/env` 默认对敏感键（`password`、`secret`、`token`、`apiKey`、`dsn` 等）脱敏为 `***`。
- pprof 单次采样时长上限为 `300s`（超过夹紧或返回 `400`），`/debug/pprof/symbol` POST 请求体限制为 `1 MiB`（响应限制 `4 MiB`）。

注意：默认监听 `127.0.0.1`；若改为 `0.0.0.0` 对外暴露，请配置 `authToken` 或通过网络策略限制访问。

## 多服务器支持

Jupiter 框架支持同时运行多个服务器：

```go
// 创建 HTTP 服务器（xgin / xhertz 使用 Config 的 WithHost / WithPort 方法）
httpServer := xgin.DefaultConfig().
    WithHost("0.0.0.0").
    WithPort(8080).
    MustBuild()

// 创建 Hertz 服务器
hertzServer := xhertz.DefaultConfig().
    WithHost("0.0.0.0").
    WithPort(9092).
    MustBuild()

// 创建 Governor 服务器
govConfig := governor.StdConfig("governor")
govConfig.Host = "0.0.0.0"
govConfig.Port = 9091
govServer := govConfig.Build()

// 将所有服务器注册到应用
app.Serve(httpServer, hertzServer, govServer)
```

框架内置的服务器组件仅有 `xgin`、`xhertz`、`governor`，不提供 `xgrpc` 等 gRPC 服务器。

## 服务器生命周期

### 启动流程

Jupiter 服务器的启动流程如下：

```mermaid
graph TD
    A[创建应用] --> B[创建服务器]
    B --> C[注册服务器到应用]
    C --> D[启动应用 Run]
    D --> E[执行 BeforeRun hook]
    E --> F[启动所有服务器]
    F --> G[等待信号]
    G --> H[停止所有服务器]
    H --> I[执行 AfterStop hook]
    I --> J[释放资源]
```

### 优雅关闭

Jupiter 框架在 `app.Run()` 中监听信号（SIGINT/SIGTERM 触发 `GracefulStop`，SIGQUIT 触发 `Stop`），支持优雅关闭。可通过 `RegisterHooks` 注册关闭钩子：

```go
import (
    "github.com/weijinwen/jupiter"
    "github.com/weijinwen/jupiter/pkg/core/hooks"
)

app, err := jupiter.New()
if err != nil {
    panic(err)
}

// 注册关闭钩子
app.RegisterHooks(hooks.Stage_BeforeStop, func() {
    // 清理资源
})
```

说明：
- 信号触发的 `GracefulStop` 使用 `Application.GracefulStopTimeout` 作为 context 超时（零值时默认 3 秒，需在 `Run` 前设置）；也可在代码中直接调用 `app.GracefulStop(ctx)` 自定义超时。
- 任一服务器 `Serve` 返回错误（如运行期异常）时，`Run` 会自动优雅停止其余服务器、执行 `BeforeStop`/`AfterStop` 钩子后再返回该错误。
- `Stop`/`GracefulStop` 返回各服务器停止错误的汇总；`Run` 在整个停机流程（含 `AfterStop`）结束后才返回。
- 各服务器的排空超时由服务器配置项 `shutdownTimeout` 控制（xgin 默认 0 沿用调用方 ctx，xhertz 默认 0 沿用 Hertz 默认 5s）。
- 当前不存在 `jupiter.WithShutdownTimeout`、`AddShutdownHook` 等 API。

## 路由管理

### 路由注册

Jupiter 支持多种路由注册方式：

```go
// 直接注册路由
ginServer.GET("/users/:id", GetUser)
ginServer.POST("/users", CreateUser)
ginServer.PUT("/users/:id", UpdateUser)
ginServer.DELETE("/users/:id", DeleteUser)

// 使用路由组
userGroup := ginServer.Group("/api/v1/users")
{
    userGroup.GET("", ListUsers)
    userGroup.GET("/:id", GetUser)
    userGroup.POST("", CreateUser)
    userGroup.PUT("/:id", UpdateUser)
    userGroup.DELETE("/:id", DeleteUser)
}

// 使用中间件
userGroup.Use(middleware.Auth())
{
    userGroup.GET("", ListUsers)
    userGroup.GET("/:id", GetUser)
}
```

### 路由参数

Jupiter 支持多种路由参数类型：

```go
// 路径参数
ginServer.GET("/users/:id", func(c *gin.Context) {
    id := c.Param("id")
    c.JSON(200, gin.H{"id": id})
})

// 通配符参数
ginServer.GET("/files/*path", func(c *gin.Context) {
    path := c.Param("path")
    c.JSON(200, gin.H{"path": path})
})

// 查询参数
ginServer.GET("/search", func(c *gin.Context) {
    keyword := c.Query("keyword")
    page := c.DefaultQuery("page", "1")
    c.JSON(200, gin.H{"keyword": keyword, "page": page})
})
```

## 请求处理

### 请求绑定

Jupiter 支持自动绑定请求参数到结构体：

```go
type CreateUserRequest struct {
    Name string `json:"name" binding:"required"`
    Age  int    `json:"age" binding:"gte=0,lte=120"`
}

ginServer.POST("/users", func(c *gin.Context) {
    var req CreateUserRequest
    if err := c.ShouldBindJSON(&req); err != nil {
        c.JSON(400, gin.H{"error": err.Error()})
        return
    }
    
    // 处理请求
    user := CreateUser(req.Name, req.Age)
    c.JSON(200, user)
})
```

### 响应格式化

Jupiter 支持多种响应格式：

```go
// JSON 响应
ginServer.GET("/users/:id", func(c *gin.Context) {
    user := GetUser(c.Param("id"))
    c.JSON(200, user)
})

// XML 响应
ginServer.GET("/users/:id/xml", func(c *gin.Context) {
    user := GetUser(c.Param("id"))
    c.XML(200, user)
})

// 字符串响应
ginServer.GET("/ping", func(c *gin.Context) {
    c.String(200, "pong")
})

// 文件响应
ginServer.GET("/download", func(c *gin.Context) {
    c.File("./files/example.pdf")
})
```

## 错误处理

### 错误定义

Jupiter 提供了统一的错误处理机制：

```go
// 定义错误（xerror 无错误码参数：New(message) / Wrap(err, message)）
var (
    ErrUserNotFound = xerror.New("用户不存在")
    ErrInvalidParam = xerror.InvalidInput("param", "参数错误")
)

// 使用错误
ginServer.GET("/users/:id", func(c *gin.Context) {
    user, err := GetUser(c.Param("id"))
    if err != nil {
        if xerror.IsNotFound(err) {
            c.JSON(404, gin.H{"error": "用户不存在"})
            return
        }
        c.JSON(500, gin.H{"error": "内部错误"})
        return
    }
    c.JSON(200, user)
})
```

### 全局错误处理

Jupiter 支持全局错误处理中间件。`xerror.Error` 字段只有 `Err`、`Message`、`Stack`，不包含 `Code`、`Details`，业务状态码需自行映射：

```go
// 全局错误处理中间件
ginServer.Use(func(c *gin.Context) {
    c.Next()

    // 处理错误
    if len(c.Errors) > 0 {
        err := c.Errors.Last()
        var xerr *xerror.Error
        if errors.As(err.Err, &xerr) {
            code := 500
            if xerror.IsNotFound(err.Err) {
                code = 404
            }
            c.JSON(code, gin.H{"error": xerr.Message})
        } else {
            c.JSON(500, gin.H{"error": "内部错误"})
        }
    }
})
```

## 最佳实践

### 1. 服务器分离

将不同功能的服务器分离：

```go
// API 服务器
apiServer := xgin.DefaultConfig().
    WithHost("0.0.0.0").
    WithPort(8080).
    MustBuild()

// 管理服务器
adminServer := xgin.DefaultConfig().
    WithHost("127.0.0.1").
    WithPort(8081).
    MustBuild()

// 注册到应用
app.Serve(apiServer, adminServer)
```

### 2. 错误处理

统一错误处理格式：

```go
type ErrorResponse struct {
    Code    int    `json:"code"`
    Message string `json:"message"`
    Details any    `json:"details,omitempty"`
}

// 全局错误处理
ginServer.Use(func(c *gin.Context) {
    c.Next()

    if len(c.Errors) > 0 {
        err := c.Errors.Last()
        var xerr *xerror.Error
        if errors.As(err.Err, &xerr) {
            code := 500
            if xerror.IsNotFound(err.Err) {
                code = 404
            }
            c.JSON(code, ErrorResponse{
                Code:    code,
                Message: xerr.Message,
            })
        } else {
            c.JSON(500, ErrorResponse{
                Code:    500,
                Message: "内部错误",
            })
        }
    }
})
```

### 3. 健康检查

实现有效的健康检查：

```go
// 健康检查端点
ginServer.GET("/health", func(c *gin.Context) {
    // 检查数据库连接
    if err := db.Ping(); err != nil {
        c.JSON(503, gin.H{"status": "unhealthy", "error": "数据库连接失败"})
        return
    }

    // 检查 Redis 连接
    if err := redisClient.Ping(context.Background()).Err(); err != nil {
        c.JSON(503, gin.H{"status": "unhealthy", "error": "Redis连接失败"})
        return
    }

    c.JSON(200, gin.H{"status": "healthy"})
})
```

## 总结

Jupiter 框架提供了丰富的服务器组件，支持多种协议和框架。通过统一的配置和接口，简化了服务器的创建和管理。合理使用这些服务器组件，可以构建高性能、高可用的微服务应用。

## 下一步

- 了解 [客户端组件](./clients.md)
- 学习 [存储组件](./stores.md)
- 探索 [缓存组件](./caches.md)
- 查看 [配置系统](./config.md)
