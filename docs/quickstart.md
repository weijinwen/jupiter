# 快速开始

本指南将帮助您快速上手 Jupiter 微服务框架，从安装到创建第一个应用。

## 环境要求

- Go 1.27.0 或更高版本
- Git

## 安装

### 安装 Jupiter

```bash
go get -u github.com/weijinwen/jupiter
```

### 获取源码并下载依赖（可选）

```bash
# 克隆项目
git clone https://github.com/weijinwen/jupiter.git
cd jupiter

# 下载依赖
go mod download

# 运行测试 / 编译检查
go test ./...
go build ./...
```

## 创建第一个应用

### 1. 创建项目目录

```bash
mkdir my-jupiter-app && cd my-jupiter-app
```

### 2. 初始化 Go 模块

```bash
go mod init my-jupiter-app
```

### 3. 创建配置文件

创建 `config.toml` 文件：

```toml
# [app] 为业务自定义配置，框架不会自动读取
[app]
name = "my-jupiter-app"
region = "default"
zone = "local"
env = "development"

# 组件配置键必须带 jupiter. 前缀；xgin.StdConfig("http") 对应 jupiter.server.http
[jupiter.server.http]
port = 8080
host = "0.0.0.0"
```

### 4. 创建主应用文件

创建 `main.go` 文件：

```go
package main

import (
    "github.com/gin-gonic/gin"
    "github.com/weijinwen/jupiter"
    "github.com/weijinwen/jupiter/pkg/server/xgin"
)

func main() {
    // 创建应用（解析命令行参数；传入 --config 时由 flag Action 加载配置）
    app, err := jupiter.New()
    if err != nil {
        panic(err)
    }

    // 创建 Gin 服务器：读取 config.toml 中的 [jupiter.server.http]
    ginServer := xgin.StdConfig("http").MustBuild()

    // 注册路由
    ginServer.GET("/health", func(c *gin.Context) {
        c.JSON(200, gin.H{"status": "ok"})
    })

    ginServer.GET("/hello", func(c *gin.Context) {
        name := c.Query("name")
        if name == "" {
            name = "World"
        }
        c.JSON(200, gin.H{"message": "Hello, " + name + "!"})
    })

    // 将服务器注册到应用
    app.Serve(ginServer)

    // 启动应用（收到 SIGINT/SIGTERM 时优雅停止）
    if err := app.Run(); err != nil {
        panic(err)
    }
}
```

### 5. 下载依赖

```bash
go mod tidy
```

### 6. 运行应用

```bash
go run main.go --config=config.toml
```

> 说明：配置只在显式传入 `--config` 时加载；不传时 `StdConfig("http")` 会使用默认端口 9091。

### 7. 访问应用

打开浏览器或使用 curl 访问以下端点：

```bash
# 健康检查
curl http://localhost:8080/health

# 问候接口
curl http://localhost:8080/hello
curl http://localhost:8080/hello?name=Jupiter
```

## 下一步

现在您已经成功创建了第一个 Jupiter 应用，接下来可以：

- 学习 [核心概念](./concepts.md)
- 了解 [配置系统](./config.md)
- 探索 [服务器组件](./servers.md)
- 尝试 [客户端组件](./clients.md)
- 查看 [存储组件](./stores.md)

## 常见问题

### Q: 如何修改服务器端口？

A: 在 `config.toml` 文件中修改 `jupiter.server.http.port` 的值：

```toml
[jupiter.server.http]
port = 9090  # 修改为您需要的端口
```

### Q: 如何添加数据库支持？

A: 首先在 `config.toml` 中添加数据库配置（`gorm.StdConfig("default")` 读取 `jupiter.database.default`，MySQL 使用 Go 驱动 DSN 格式，PostgreSQL 需以 `postgres://` 或 `postgresql://` 开头，SQLite 支持 `file:`/`:memory:`/`data.db`/`sqlite://` 形式）：

```toml
[jupiter.database.default]
dsn = "user:password@tcp(localhost:3306)/dbname?charset=utf8mb4&parseTime=True&loc=Local"
```

然后在代码中使用：

```go
import "github.com/weijinwen/jupiter/pkg/store/gorm"

// 获取数据库连接（需先加载配置；MustSingleton 返回进程内单例）
db := gorm.StdConfig("default").MustBuild()
```

### Q: 如何添加 Redis 支持？

A: 首先在 `config.toml` 中添加 Redis 配置（`addr` 为字符串数组）：

```toml
[jupiter.redis.default]
addr = ["localhost:6379"]
password = ""
db = 0
```

然后在代码中使用：

```go
import "github.com/weijinwen/jupiter/pkg/client/redis"

// 获取 Redis 客户端
client := redis.StdConfig("default").MustSingleton()
```

### Q: 如何添加 Kafka 支持？

A: 当前框架未内置 Kafka 客户端，`pkg/client` 仅提供 `redis` 与 `resty`。如需使用 Kafka，请自行引入第三方客户端（如 `github.com/segmentio/kafka-go`）并在业务代码中管理连接。

### Q: 如何添加日志？

A: Jupiter 默认已经集成了日志组件，您可以直接使用：

```go
import (
    "errors"

    "github.com/weijinwen/jupiter/pkg/xlog"
)

func main() {
    // 获取默认日志器
    logger := xlog.Jupiter()

    // 记录日志
    logger.Info("应用启动成功")
    logger.Error("发生错误", xlog.FieldErr(errors.New("示例错误")))
}
```

## 更多资源

- [探索客户端组件](./clients.md)
- [学习存储组件](./stores.md)
