# Jupiter 命令行参数

本文档介绍 Jupiter 框架的命令行参数解析模块，包括参数注册、解析和使用方法。

## 概述

Jupiter 提供了命令行参数解析功能，支持 String/Bool/Int/Uint/Float64 等参数类型，支持在解析后执行 Action 钩子函数；`StringFlag` 与 `BoolFlag` 支持通过 `EnvVar` 字段绑定环境变量（`IntFlag`/`UintFlag`/`Float64Flag` 无 `EnvVar` 字段）。框架未内置独立的参数校验框架，可在 Action 中自行校验。

## 基本使用

### 注册参数

```go
package main

import (
    "github.com/weijinwen/jupiter/pkg/flag"
)

func main() {
    // 注册参数
    flag.Register(
        &flag.StringFlag{
            Name:    "app-config",
            Usage:   "配置文件路径",
            EnvVar:  "APP_CONFIG",
            Default: "config.toml",
        },
        &flag.BoolFlag{
            Name:    "debug",
            Usage:   "调试模式",
            EnvVar:  "APP_DEBUG",
            Default: false,
        },
        &flag.IntFlag{
            Name:    "port",
            Usage:   "服务端口",
            Default: 8080,
        },
    )

    // 解析参数
    err := flag.Parse()
    if err != nil {
        panic(err)
    }

    // 获取参数值
    config := flag.String("app-config")
    debug := flag.Bool("debug")
    port := flag.Int("port")
}
```

### 内置参数

导入相应包后，Jupiter 会自动注册以下常用参数：

| 参数 | 类型 | 默认值 | 说明 | 注册位置 |
| --- | --- | --- | --- | --- |
| `--help` | bool | `false` | 打印帮助并退出 | `pkg/flag` |
| `--version` | bool | `false` | 打印版本并退出 | `pkg/core/application` |
| `--envPrefix` | string | `APP_` | 环境变量前缀 | `pkg/conf` |
| `--config` | string | `""` | 配置文件路径（TOML/YAML/JSON 或 `http(s)://` 数据源） | `pkg/conf` |
| `--config-tag` | string | `mapstructure` | 配置解码 tag 名 | `pkg/conf` |
| `--config-namespace` | string | `jupiter` | 配置内建组件默认命名空间 | `pkg/conf` |
| `--watch` | bool | `false` | 开启配置热更新（EnvVar: `JUPITER_CONFIG_WATCH`） | `pkg/conf` |
| `--host` | string | `""` | 服务主机地址 | `pkg/server` |
| `--cmd` | string | `""` | 要执行的 worker 命令名 | `pkg/worker` |
| `--cmd-timeout` | string | `30m` | worker 命令执行超时 | `pkg/worker` |

```go
// 读取内置参数
host := flag.String("host")
config := flag.String("config")
watch := flag.Bool("watch")
```

### 子命令解析

`flag.Parse()` 将第一个位置参数作为子命令，后续位置参数可通过 `flag.SubcommandArgs()` 读取。

```go
flag.Parse()

sub := flag.Subcommand()      // 如 "serve"、"migration:run"、"run"
args := flag.SubcommandArgs() // 如 ["send-email"]
```

子命令前后都可以写 flag。`--config config.toml` 中的 `config.toml` 会作为 flag 值解析。嵌入的标准 `FlagSet.Args()` 保留第一个位置参数开始的原始参数，或保留解析结束符 `--` 之后的参数。

## 参数类型

### StringFlag（字符串参数）

```go
&flag.StringFlag{
    Name:     "name",           // 参数名（支持逗号分隔多个别名）
    Usage:    "用户名称",        // 使用说明
    EnvVar:   "APP_NAME",       // 环境变量名
    Default:  "default",        // 默认值
    Variable: &name,            // 绑定变量（可选）
    Action: func(name string, fs *flag.FlagSet) {
        // 解析后的回调函数
    },
}
```

### BoolFlag（布尔参数）

```go
&flag.BoolFlag{
    Name:     "verbose",
    Usage:    "详细输出",
    EnvVar:   "APP_VERBOSE",
    Default:  false,
    Variable: &verbose,
    Action: func(name string, fs *flag.FlagSet) {
        // 回调函数
    },
}
```

### IntFlag（整数参数）

```go
&flag.IntFlag{
    Name:     "port",
    Usage:    "服务端口",
    Default:  8080,
    Variable: &port,
    Action: func(name string, fs *flag.FlagSet) {
        // 回调函数
    },
}
```

### UintFlag（无符号整数参数）

```go
&flag.UintFlag{
    Name:     "max-conn",
    Usage:    "最大连接数",
    Default:  100,
    Variable: &maxConn,
}
```

### Float64Flag（浮点数参数）

```go
&flag.Float64Flag{
    Name:     "ratio",
    Usage:    "比率",
    Default:  1.0,
    Variable: &ratio,
}
```

## 获取参数值

> 以下获取方式要求对应参数已通过 `flag.Register` 注册或为框架内置参数。

### 带错误返回的获取方式

```go
// 获取字符串参数
name, err := flag.StringE("name")
if err != nil {
    log.Printf("参数 %s 未定义", "name")
}

// 获取布尔参数
debug, err := flag.BoolE("debug")
if err != nil {
    log.Printf("参数 %s 未定义", "debug")
}

// 获取整数参数
port, err := flag.IntE("port")
if err != nil {
    log.Printf("参数 %s 未定义", "port")
}

// 获取无符号整数参数
maxConn, err := flag.UintE("max-conn")
if err != nil {
    log.Printf("参数 %s 未定义", "max-conn")
}

// 获取浮点数参数
ratio, err := flag.Float64E("ratio")
if err != nil {
    log.Printf("参数 %s 未定义", "ratio")
}
```

### 简化获取方式（忽略错误）

```go
name := flag.String("name")
debug := flag.Bool("debug")
port := flag.Int("port")
maxConn := flag.Uint("max-conn")
ratio := flag.Float64("ratio")
```

## 环境变量绑定

当前实现中，`Lookup` 仅在参数当前值为空字符串时才回退读取 `EnvVar`。由于 `Apply` 时已写入 `Default`，**`Default` 非空的参数（包括默认 `false` 的 `BoolFlag`）会屏蔽环境变量**；实际生效条件为：默认值留空时环境变量可生效。优先级现状为：命令行参数 > 默认值 > 环境变量（仅当默认值为空时环境变量才参与）。该行为计划后续修复为标准的 命令行 > 环境变量 > 默认值。

### 使用方法

```go
&flag.StringFlag{
    Name:    "database-url",
    Usage:   "数据库连接地址",
    EnvVar:  "DATABASE_URL",  // 环境变量名
    Default: "",              // 留空，环境变量才会生效
}
```

### 优先级说明

```bash
# 1. 命令行参数优先级最高
./app --database-url="remote-db:5432"

# 2. Default 非空时直接使用默认值，环境变量不生效
# Default: "localhost:5432"

# 3. Default 为空时回退环境变量
export DATABASE_URL="env-db:5432"
./app
```

## 参数别名

支持为参数定义多个别名，使用逗号分隔：

```go
&flag.StringFlag{
    Name:    "config, c",  // 支持 --config 或 -c
    Usage:   "配置文件路径",
    Default: "config.toml",
}
```

## 回调函数 (Action)

在参数解析完成后执行回调函数：

```go
&flag.StringFlag{
    Name:   "log-level",
    Usage:  "日志级别",
    Default: "info",
    Action: func(name string, fs *flag.FlagSet) {
        // 参数解析完成后执行
        level := fs.String(name)
        log.Printf("日志级别: %s", level)
    },
}
```

## 自定义 FlagSet

`pkg/flag.FlagSet` 的 `flags`、`actions`、`environs` 字段未导出，内嵌的 `*flag.FlagSet` 也未在包外初始化，因此当前**不支持在包外自行构造 `FlagSet`**，请统一使用包级 API（`flag.Register`、`flag.Parse`、`flag.String` 等）操作全局 `FlagSet`。

## 在 Application 中使用

Jupiter Application 自动集成命令行参数解析：

```go
package main

import (
    "log"

    "github.com/weijinwen/jupiter/pkg/core/application"
    "github.com/weijinwen/jupiter/pkg/flag"
)

func main() {
    // 注册自定义参数（需在 Parse 前注册）
    flag.Register(
        &flag.StringFlag{
            Name:    "app-name",
            Usage:   "应用名称",
            Default: "my-app",
        },
    )

    // 创建应用（initialize 内会调用 flag.Parse 自动解析参数）
    app := application.DefaultApp()

    // 运行应用
    if err := app.Run(); err != nil {
        log.Fatal(err)
    }
}
```

### 禁用参数解析

`WithDisable(DisableParserFlag)` 会在 `parseFlags` 中跳过 `flag.Parse()`。注意 `DefaultApp()`/`New()` 在 `initialize()` 内已执行解析，创建后再设置无法阻止首次解析；应使用零值实例在 `Startup` 之前设置：

```go
app := &application.Application{}
app.WithOptions(application.WithDisable(application.DisableParserFlag))
if err := app.Startup(); err != nil {
    panic(err)
}
```

## 最佳实践

### 1. 参数命名规范

```go
// 使用 kebab-case 命名
&flag.StringFlag{
    Name:    "log-level",      // 推荐
    // Name:   "logLevel",      // 不推荐
    // Name:   "log_level",     // 不推荐
}
```

### 2. 提供有意义的 Usage

```go
&flag.StringFlag{
    Name:  "config",
    Usage: "配置文件路径，支持 TOML 格式",  // 清晰说明
}
```

### 3. 合理使用环境变量

```go
// 敏感信息使用环境变量
&flag.StringFlag{
    Name:   "db-password",
    Usage:  "数据库密码",
    EnvVar: "DB_PASSWORD",  // 敏感信息不设默认值
}
```

### 4. 参数验证

```go
&flag.IntFlag{
    Name:    "port",
    Usage:   "服务端口",
    Default: 8080,
    Action: func(name string, fs *flag.FlagSet) {
        port := fs.Int("port")
        if port < 1 || port > 65535 {
            log.Fatalf("端口号无效: %d", port)
        }
    },
}
```

## 示例

### 完整示例

```go
package main

import (
    "fmt"
    "log"

    "github.com/weijinwen/jupiter/pkg/flag"
)

func main() {
    // 注册参数
    flag.Register(
        &flag.StringFlag{
            Name:    "config, c",
            Usage:   "配置文件路径",
            EnvVar:  "APP_CONFIG",
            Default: "config.toml",
        },
        &flag.BoolFlag{
            Name:    "debug, d",
            Usage:   "启用调试模式",
            EnvVar:  "APP_DEBUG",
            Default: false,
        },
        &flag.IntFlag{
            Name:    "port, p",
            Usage:   "HTTP 服务端口",
            Default: 8080,
            Action: func(name string, fs *flag.FlagSet) {
                port := fs.Int("port")
                if port < 1 || port > 65535 {
                    log.Fatalf("无效的端口号: %d", port)
                }
            },
        },
        &flag.StringFlag{
            Name:   "log-level",
            Usage:  "日志级别 (debug, info, warn, error)",
            EnvVar: "APP_LOG_LEVEL",
            Default: "info",
        },
    )

    // 解析参数
    err := flag.Parse()
    if err != nil {
        log.Fatalf("解析参数失败: %v", err)
    }

    // 使用参数
    config := flag.String("config")
    debug := flag.Bool("debug")
    port := flag.Int("port")
    logLevel := flag.String("log-level")

    fmt.Printf("配置文件: %s\n", config)
    fmt.Printf("调试模式: %v\n", debug)
    fmt.Printf("服务端口: %d\n", port)
    fmt.Printf("日志级别: %s\n", logLevel)
}
```

## 下一步

- 了解 [配置系统](./config.md)
- 学习 [核心模块](./core.md)
- 探索 [服务器组件](./servers.md)
