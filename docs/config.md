# Jupiter 配置管理

本文档介绍 Jupiter 框架的配置系统，包括配置加载方式、配置解析、环境变量、动态配置以及各组件的配置说明。

## 概述

Jupiter 框架提供统一的配置管理能力，核心实现位于 `pkg/conf`。配置加载后保存在全局的 `Configuration` 实例中，各组件通过 `conf.Get*/UnmarshalKey` 读取自己的配置。

### 功能特性

- **配置文件与数据源**：支持通过 `--config` 加载本地文件（TOML/YAML/JSON）以及 HTTP(S) 配置源
- **环境变量载入**：支持通过 `--envPrefix` 将匹配前缀的环境变量载入配置（当前实现存在已知缺陷，见下文）
- **动态配置**：支持文件/HTTP 数据源监听，变更时触发 `OnChange` 回调
- **组件配置**：各组件通过 `StdConfig(name)` / `RawConfig(key)` 读取独立配置节，配置键默认带 `jupiter.` 前缀
- 不支持 etcd 配置源，也不支持配置加密存储

## 配置结构

### 业务自定义配置示例

`pkg/conf` 以扁平 map 保存配置，不对配置键做强制约束，业务可以自定义任意结构。例如：

```toml
# 业务自定义配置（框架本身不读取 [app.*] 下的 name/version/env 等字段；
# 注意 AppMode() 优先读 APP_MODE 环境变量，其次读配置键 jupiter.mode）
[app]
name = "example-service"
version = "1.0.0"
region = "default"
zone = "default"

[app.dev]
env = "development"
debug = true

[app.prod]
env = "production"
debug = false
```

说明：框架没有按环境自动合并 `[app.dev]`/`[app.prod]` 等分层的逻辑，需要业务代码自行选择读取对应键。

### 常用组件配置节

各组件通过 `StdConfig(name)` 经 `constant.ConfigKey` 拼接默认的 `jupiter.` 前缀读取配置，常见配置键如下：

```toml
# HTTP 服务器（xgin.StdConfig("http")）
[jupiter.server.http]
host = "0.0.0.0"
port = 8080
mode = "debug"

# 数据库（gorm.StdConfig("default")）
[jupiter.database.default]
dsn = "user:password@tcp(localhost:3306)/dbname?charset=utf8mb4&parseTime=True&loc=Local"
maxOpenConns = 100
maxIdleConns = 10
connMaxLifetime = "1h"

# Redis（redis.StdConfig("default")）
[jupiter.redis.default]
addr = ["localhost:6379"]
db = 0
poolSize = 10

# 日志（xlog 配置键为 {prefix}.logger.{name}，默认 prefix 为 jupiter）
[jupiter.logger.default]
level = "info"
dir = "/tmp/log"
name = "app.json"
```

### 框架真实读取的配置键

- `jupiter.mode`：`pkg.AppMode()` 在 `APP_MODE` 为空时的回退配置（`pkg/env.go`）
- `app.maxProc`：`autoproc` 读取并设置 `GOMAXPROCS`（`pkg/core/autoproc/autoproc.go`）
- `app.logger`：xlog 初始化时检测到该键存在则把日志配置前缀改为 `app`（`pkg/xlog/config.go`）
- 其余配置键由各组件 `StdConfig`/`RawConfig` 定义，详见各组件文档。

## 配置加载

### 从文件加载（`--config`）

最常用的方式是通过命令行参数 `--config` 指定配置文件，由 `pkg/conf/init.go` 中注册的 flag Action 完成加载（此时 flags 已解析）：

```bash
# TOML
go run main.go --config=config.toml

# JSON
go run main.go --config=config.json

# YAML
go run main.go --config=config.yaml
```

行为说明：

- 按配置文件路径扩展名选择解析器：`.toml` 使用 `toml.Unmarshal`（默认），`.yaml`/`.yml` 使用 `yaml.Unmarshal`，`.json` 使用 `json.Unmarshal`；未知扩展名或加载失败会 `log.Fatalf` 退出。
- 加载前后分别执行 `Stage_BeforeLoadConfig` 与 `Stage_AfterLoadConfig` 钩子；首次加载完成后触发所有 `conf.OnLoaded` 回调（xlog、worker、metric、autoproc 等组件依赖该回调初始化）。
- **不传 `--config` 时不会触发加载**（除非手动调用 `conf.LoadFromReader`/`conf.LoadFromDataSource`）。

### 代码中加载

`pkg/conf` 提供了以下真实入口：

```go
import (
    "os"

    "github.com/BurntSushi/toml"
    "github.com/weijinwen/jupiter/pkg/conf"
)

// 从 io.Reader 加载
f, err := os.Open("config.toml")
if err != nil {
    panic(err)
}
defer f.Close()
if err := conf.LoadFromReader(f, toml.Unmarshal); err != nil {
    panic(err)
}

// 从自定义 DataSource 加载
// conf.LoadFromDataSource(ds, toml.Unmarshal)
```

- `conf.LoadFromReader(r io.Reader, unmarshaller Unmarshaller) error`
- `conf.LoadFromDataSource(ds DataSource, unmarshaller Unmarshaller) error`
- 多次加载会合并到同一份配置 map 中，后加载的同名键覆盖先加载的值。

### 从 HTTP(S) 加载

框架注册了 `http`、`https` scheme 的数据源（`pkg/conf/datasource/http`），可直接通过 `--config` 使用：

```bash
go run main.go --config="http://config-server/config.toml?name=myapp&env=prod&target=default&port=8080"
```

说明：

- `file` scheme 与无 scheme 的路径均走文件数据源；`http`/`https` 走 yasee 协议数据源。
- HTTP 数据源要求 URL 查询参数 `name`、`env`、`target`、`port` 至少有一个非空（用于组成缓存 key），响应体格式为：
  `{"code":200,"msg":"","data":{"content":"...配置内容...","last_revision":1}}`，其中 `data.content` 为配置文件文本。
- 开启 watch 时会周期性请求（携带 `watch=true` 查询参数），当响应 `code == 200` 时更新配置并通知变更；请求失败时可能尝试从本地 `configCacheDir` 缓存读取。该数据源为定制协议，无超时/自定义 Header 配置项。

### 环境变量载入（`--envPrefix`）

`pkg/conf/init.go` 注册了 `--envPrefix` 参数（默认 `APP_`），显式传入时其 Action 会调用 `Configuration.LoadEnvironments(prefix)` 将匹配前缀的环境变量写入配置：

```bash
go run main.go --config=config.toml --envPrefix=APP_
```

当前实现细节（`pkg/conf/conf.go` 的 `LoadEnvironments`）：

- 遍历 `os.Environ()`，只处理以 `prefix` 开头的条目；
- key 计算为 `strings.ToLower(strings.ReplaceAll(env, "_", "."))`（整条 `KEY=VALUE` 参与转换，不剥离前缀，也不处理 `__` 层级规则）；
- 取值目前写作 `os.Getenv(env)`（把整条 `KEY=VALUE` 当作环境变量名查询），存在缺陷。

因此环境变量载入的现状以源码为准，暂不建议依赖上述转换规则；该实现属于待修复项。

### 不支持的数据源

仓库没有 etcd 数据源与 `conf.LoadFromEtcd` 等 API，也没有包级 `conf.LoadFromHTTP`/`conf.LoadFromEnv`/`conf.Load`/`conf.Watch` 等函数。如需求加载其它数据源，可自行实现 `conf.DataSource` 接口并通过 `conf.Register(scheme, creator)` 注册。

## 配置解析

### 定义配置结构

`conf.UnmarshalKey` 使用 `mapstructure` 解码，默认 TagName 为 `mapstructure`（可通过 `conf.TagNameTOML()`/`TagNameJSON()`/`TagNameYAML()` 或 `--config-tag` 修改），并自动支持字符串到 `time.Duration` 的转换。因此结构体 tag 应写成：

```go
type Config struct {
    App    AppConfig    `mapstructure:"app"`
    Server ServerConfig `mapstructure:"server"`
    Store  StoreConfig  `mapstructure:"store"`
}

type AppConfig struct {
    Name    string `mapstructure:"name"`
    Version string `mapstructure:"version"`
    Region  string `mapstructure:"region"`
    Zone    string `mapstructure:"zone"`
    Env     string `mapstructure:"env"`
    Debug   bool   `mapstructure:"debug"`
}

type HTTPConfig struct {
    Host string `mapstructure:"host"`
    Port int    `mapstructure:"port"`
    Mode string `mapstructure:"mode"`
}

type MySQLConfig struct {
    DSN             string        `mapstructure:"dsn"`
    MaxOpenConns    int           `mapstructure:"maxOpenConns"`
    MaxIdleConns    int           `mapstructure:"maxIdleConns"`
    ConnMaxLifetime time.Duration `mapstructure:"connMaxLifetime"`
}
```

如果配置文件中使用 TOML 且希望按 `toml` tag 解码，可传入 `conf.TagNameTOML()`：

```go
type TOMLConfig struct {
    Name string `toml:"name"`
}
```

### 读取配置到结构体

```go
var cfg Config

// key 传入 "" 表示解码整个配置
if err := conf.UnmarshalKey("", &cfg); err != nil {
    panic(err)
}

// 读取指定配置节
var httpCfg HTTPConfig
if err := conf.UnmarshalKey("jupiter.server.http", &httpCfg); err != nil {
    panic(err)
}

// 使用配置
fmt.Printf("应用名称: %s\n", cfg.App.Name)
fmt.Printf("HTTP 端口: %d\n", httpCfg.Port)
```

说明：

- `UnmarshalKey` 按字面 key 查找，不自动拼接 `jupiter.` 前缀；
- 键不存在时返回包裹了 `conf.ErrInvalidKey` 的错误（`errors.Wrap(ErrInvalidKey, key)`），调用方可用 `errors.Cause(err) == conf.ErrInvalidKey` 判断；
- 读取单个值可使用 `conf.Get`、`conf.GetString`、`conf.GetInt`、`conf.GetInt64`、`conf.GetBool`、`conf.GetDuration`、`conf.GetStringSlice`、`conf.Traverse` 等；
- 框架未内置结构体校验（没有 `validate` tag / `WithValidate` 逻辑），需要业务自行校验配置。

## 动态配置

### 开启热更新

通过 `--watch` 参数开启（`pkg/conf/init.go` 注册，bool，默认 false）：

```bash
go run main.go --config=config.toml --watch
```

`--watch` 的 `EnvVar` 为 `JUPITER_CONFIG_WATCH`，但当前 `pkg/flag` 的 `Lookup` 只在 flag 当前值为空时才回退环境变量，而 bool flag 默认值 `false` 非空，因此该环境变量当前实际不会生效，请显式传入 `--watch`。

数据源监听行为：

- 文件数据源：使用 fsnotify 监听配置文件所在目录，仅响应目标文件的 `Write|Create` 事件（原子替换产生的 `Rename` 事件当前不会触发 reload）。
- HTTP 数据源：watch 开启时后台轮询，收到新版本时触发更新。

### 监听配置变更

使用 `conf.OnChange` 监听配置变更，注意回调签名为 `func(*conf.Configuration)`：

```go
conf.OnChange(func(c *conf.Configuration) {
    fmt.Println("配置已更新")
    // 从 c 或 conf 包读取新值
    name := c.GetString("app.name")
    _ = name
})
```

说明：

- 热更新会重新解析并应用配置（当前 `Configuration.apply` 采用合并语义，删除的键不会从已有 override 中移除）；
- 变更只触发 `OnChange` 回调，不会再次触发 `OnLoaded`（依赖 `OnLoaded` 的组件初始化逻辑不会因热更新重跑）；
- `conf.OnLoaded(fn func(*conf.Configuration))` 用于注册首次加载完成回调，若配置已加载则立即执行。

## 配置前缀与常见坑

### 默认前缀 `jupiter`

`pkg/core/constant/config.go` 定义：

```go
var configPrefix = "jupiter"

func ConfigKey(key ...string) string {
    if configPrefix == "" {
        return strings.Join(key, ".")
    }
    return configPrefix + "." + strings.Join(key, ".")
}
```

各组件 `StdConfig(name)` 实际查找的配置键：

| 组件 | 调用 | 实际配置键 |
|------|------|-----------|
| xgin | `xgin.StdConfig("http")` | `jupiter.server.http` |
| xhertz | `xhertz.StdConfig("hertz")` | `jupiter.server.hertz` |
| governor | `governor.StdConfig("governor")` | `jupiter.server.governor` |
| gorm | `gorm.StdConfig("mysql")` | `jupiter.database.mysql` |
| redis | `redis.StdConfig("default")` | `jupiter.redis.default` |
| resty | `resty.StdConfig("example")` | `jupiter.resty.example` |
| meilisearch | `meilisearch.StdConfig("default")` | `jupiter.search.default` |
| elasticsearch | `elasticsearch.StdConfig("default")` | `jupiter.es.default` |
| xfreecache/v2 | `StdConfig("default")` | `jupiter.cache.default`（随 `constant.SetConfigPrefix` 变化；容量键为 `jupiter.cache.size`） |
| xgolanglru | `StdConfig("default")` | `jupiter.xgolanglru.default`（随 `constant.SetConfigPrefix` 变化） |

例外：

- `xlog.StdConfig(prefix, name)` 使用 `prefix + ".logger." + name`，不走 `ConfigKey`；xlog 初始化时使用 `constant.GetConfigPrefix()`（默认 `jupiter`），若存在 `app.logger` 则改用 `app` 作为前缀。
- 自定义前缀：可在应用启动早期调用 `constant.SetConfigPrefix("myapp")`，或调用 `constant.SetConfigPrefix("")` 去掉前缀（此时 `xgin.StdConfig("http")` 对应 `server.http`）。
- `conf.UnmarshalKey`、`conf.Get` 等按字面 key 查找，不会自动加前缀；`RawConfig(key)` 需要传入完整键（例如 `elasticsearch.RawConfig("jupiter.es.custom")`）。

### 缺前缀/缺配置节的后果

不同组件对“配置键不存在”的处理不一致：

- **静默回落默认值**：`xgin.RawConfig`、`xhertz.RawConfig` 对 `ErrInvalidKey` 不报错，直接使用 `DefaultConfig()`；`governor.RawConfig` 在 `conf.Get(key) == nil` 时返回默认配置；`xlog.RawConfig` 通过 `UnmarshalWithExpect` 在失败时返回预期默认配置；`redis.RawConfig`、`resty.RawConfig`、`gorm.RawConfig` 忽略 `ErrInvalidKey` 回落默认值（仅格式解析失败时 panic；`redis`/`resty` 因默认 `addr` 为空会在 `Build()` 返回错误，`gorm` 因默认 `dsn` 为空会在 `MustBuild()`/`MustSingleton()` panic）；`xfreecache/v2`、`xgolanglru` 的 `StdConfig` 在缺键时打 warn 并返回默认配置。
- **panic**：`meilisearch`、`elasticsearch` 的 `RawConfig` 在 `UnmarshalKey` 返回错误（包括配置节不存在）时直接 panic。

因此，在配置文件中漏写 `jupiter.` 前缀时：xgin/xhertz/governor/xlog 会悄悄使用默认值，redis/resty 会在 `Build()` 时因 `addr` 为空报错，gorm 会在 `MustBuild()`/`MustSingleton()` 时因 `dsn` 为空 panic，而 meilisearch/elasticsearch 会在构建配置时 panic。排查配置不生效时，先确认配置文件表头与组件实际查找的键一致。

### 键名用 camelCase

`mapstructure` 按字段名大小写不敏感匹配，但不处理下划线转换。多词配置键必须写成驼峰形式，例如：

- `readTimeout`、`writeTimeout`、`idleTimeout`、`slowThreshold`
- `maxOpenConns`、`maxIdleConns`、`connMaxLifetime`
- `poolSize`、`minIdleConns`、`dialTimeout`
- `enableMetric`、`disableMetric`、`disableCORS`

写 `max_open_conns`、`read_timeout` 等 snake_case 键不会匹配到对应字段。

### 其它常见坑

- **配置加载时机**：依赖 `--config` flag Action 触发；若未传 `--config` 也未手动加载，各组件读取不到配置，worker 的 `--cmd` 也不会执行。
- **数组类型**：`redis.Config.Addr` 为 `[]string`，TOML 中应写 `addr = ["localhost:6379"]`。
- **Duration 类型**：使用 mapstructure hook 解析，字符串需为 `time.ParseDuration` 可接受的格式（如 `"300ms"`、`"5s"`、`"1h"`）。
- **键大小写与原始 map**：TOML/YAML 解析后的键保持原样；查找按字面路径进行（`conf.Get("jupiter.server.http")`）。
- **热更新**：见上节，删除键不会生效且不会重跑 `OnLoaded`；reflush 失败时当前仍会触发 `OnChanges`（详见源码 `pkg/conf/conf.go`）。

## 组件配置控制

各组件通过自身 `Config` 结构体字段控制功能开关，命名并不统一（存在 `Enable*` 与 `Disable*`），默认值也因组件而异。

### Redis 组件配置

| 配置项 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `addr` | []string | - | Redis 地址列表（必填，否则 `Build` 返回 error） |
| `username` | string | "" | 用户名 |
| `password` | string | "" | 密码 |
| `db` | int | 0 | 数据库编号 |
| `poolSize` | int | 200 | 连接池大小 |
| `maxRetries` | int | 0（go-redis 按默认 3 次处理；-1 不重试） | 最大重试次数 |
| `minIdleConns` | int | 20 | 最小空闲连接数 |
| `dialTimeout` | duration | 3s | 建连超时 |
| `readTimeout` | duration | 1s | 读超时 |
| `writeTimeout` | duration | 1s | 写超时 |
| `idleTimeout` | duration | 60s | 空闲连接超时（字段存在，当前未传入 go-redis，暂不生效） |
| `debug` | bool | false | 调试日志开关 |
| `slowThreshold` | duration | 0 | 慢日志阈值 |
| `enableMetric` | bool | false | 是否启用指标收集 |
| `enableAccessLog` | bool | false | 是否启用访问日志 |
| `OnDialError` | string | "error" | 连接失败级别；注意字段无 toml tag，键名写 `OnDialError`（`level` 不会匹配） |
| `lockDefaultExpiration` | duration | 30s | 分布式锁默认过期时间 |
| `lockDefaultRetryDelay` | duration | 100ms | 分布式锁默认重试间隔 |
| `lockDefaultMaxRetries` | int | -1 | 分布式锁默认最大重试次数（-1 无限） |
| `lockDefaultTimeout` | duration | 0s | 分布式锁默认获取超时（0 不超时） |

配置示例：

```toml
[jupiter.redis.default]
addr = ["127.0.0.1:6379"]
username = ""
password = ""
db = 0
poolSize = 100
minIdleConns = 10
dialTimeout = "200ms"
readTimeout = "200ms"
writeTimeout = "200ms"
idleTimeout = "80s"
OnDialError = "error"
slowThreshold = "100ms"
enableMetric = true
enableAccessLog = true
```

代码示例：

```go
// 从配置构建（配置节缺失会 panic）
client := redis.StdConfig("default").MustBuild()
// 或自行处理错误
client2, err := redis.StdConfig("default").Build()
if err != nil {
    panic(err)
}

// 使用自定义配置
cfg := &redis.Config{
    Addr:             []string{"127.0.0.1:6379"},
    DB:               0,
    PoolSize:         100,
    MinIdleConns:     10,
    DialTimeout:      200 * time.Millisecond,
    ReadTimeout:      200 * time.Millisecond,
    WriteTimeout:     200 * time.Millisecond,
    SlowLogThreshold: 100 * time.Millisecond,
    EnableMetric:     true,
    EnableAccessLog:  true,
}
client3, err := cfg.Build()
if err != nil {
    panic(err)
}
```

注：`Config` 中 `SlowLogThreshold` 的 json/toml tag 为 `slowThreshold`。

### GORM 组件配置

| 配置项 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `dsn` | string | "" | 数据库 DSN；MySQL 使用 `user:pass@tcp(host:port)/db` 形式，PostgreSQL 需以 `postgres://`/`postgresql://` 开头，SQLite 支持 `file:`、`:memory:`、`:memory:?`、`data.db` 或 `sqlite://` 前缀 |
| `debug` | bool | false | 是否开启 gorm Debug |
| `maxIdleConns` | int | 10 | 最大空闲连接数 |
| `maxOpenConns` | int | 100 | 最大活动连接数 |
| `connMaxLifetime` | duration | 300s | 连接最大存活时间 |
| `connMaxIdleTime` | duration | 0 | 空闲连接最大存活时间（0 表示不限制） |
| `level` | string | "panic" | 建连失败级别（字段为 `OnDialError`，toml tag 为 `level`，大小写不敏感；为 `"panic"` 时 panic，否则记错误并返回 `nil`） |
| `slowThreshold` | duration | 500ms | 慢查询阈值 |
| `dialTimeout` | duration | 3s | 建连探活 `PingContext` 超时 |
| `autoShadowTable` | bool | false | Deprecated：字段保留仅作向后兼容，当前未生效 |
| `detailSql` | bool | false | 慢查询日志是否打印带参数的完整 SQL（单参数 256B、整条 4096B 按 UTF-8 边界截断） |
| `retry` | int | 2 | 重试次数 |
| `retryWaitTime` | duration | 200ms | 重试等待时间 |
| `enableMetric` | bool | false | 是否启用指标收集 |

配置示例：

```toml
[jupiter.database.mysql_example]
dsn = "user:password@tcp(localhost:3306)/dbname?charset=utf8mb4&parseTime=True&loc=Local"
debug = true
maxIdleConns = 10
maxOpenConns = 100
connMaxLifetime = "300s"
connMaxIdleTime = "60s"
slowThreshold = "200ms"
detailSql = false
level = "panic"
retry = 2
retryWaitTime = "200ms"
enableMetric = true
```

代码示例：

```go
// 从配置构建（缺键回落默认值，默认 dsn 为空会在 MustBuild/MustSingleton 时 panic；MustSingleton 并发安全缓存单例并在 Stage_AfterStop 注册关闭）
db := gorm.StdConfig("mysql_example").MustBuild()
db2 := gorm.StdConfig("mysql_example").MustSingleton()

// 使用自定义配置
cfg := gorm.RawConfig("jupiter.database.mysql_example")
cfg.DSN = "user:password@tcp(localhost:3306)/dbname?charset=utf8mb4&parseTime=True&loc=Local"
cfg.MaxIdleConns = 10
cfg.MaxOpenConns = 100
cfg.ConnMaxLifetime = 300 * time.Second
cfg.SlowThreshold = 200 * time.Millisecond
cfg.DetailSQL = false
cfg.EnableMetric = true
db3 := cfg.MustBuild()
```

### MeiliSearch 组件配置

| 配置项 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `addr` | string | "" | 服务地址（必填，为空时 `Build` 返回 `no addr found`） |
| `apiKey` | string | "" | API Key |
| `timeout` | duration | 3000ms | 建连超时（赋给 `net.Dialer.Timeout`） |
| `keepAlive` | duration | 30s | TCP KeepAlive 间隔 |
| `maxIdleConns` | int | 100 | 最大空闲连接数 |
| `maxIdleConnsPerHost` | int | 100 | 每 host 最大空闲连接数 |
| `idleConnTimeout` | duration | 30s | 空闲连接超时 |
| `disableKeepAlives` | bool | false | 是否禁用 KeepAlive |
| `maxConnsPerHost` | int | 100 | 每 host 最大连接数 |
| `responseHeaderTimeout` | duration | 30s | 响应头超时 |
| `debug` | bool | false | 字段存在，当前未读取（调试输出由 `xdebug.IsDevelopmentMode()` 控制） |
| `enableMetric` | bool | true | 是否启用指标收集 |
| `enableAccessLog` | bool | false | 是否启用访问日志 |
| `slowThreshold` | duration | 1s | 慢查询阈值 |
| `onDialError` | string | "panic" | 字段存在，当前未读取 |
| `retry` | int | 2 | 重试次数 |
| `retryWaitTime` | duration | 200ms | 重试等待时间 |

配置示例：

```toml
[jupiter.search.default]
addr = "http://localhost:7700"
apiKey = ""
timeout = "3000ms"
enableMetric = true
enableAccessLog = true
slowThreshold = "100ms"
```

代码示例：

```go
// 从配置构建（配置节缺失会 panic）
client := meilisearch.StdConfig("default").MustBuild()
// 或自行处理错误
client2, err := meilisearch.StdConfig("default").Build()
if err != nil {
    panic(err)
}

// 使用自定义配置
cfg := meilisearch.RawConfig("jupiter.search.default")
cfg.Addr = "http://localhost:7700"
cfg.ApiKey = ""
cfg.Debug = false
cfg.EnableMetric = true
cfg.EnableAccessLog = true
cfg.SlowThreshold = 100 * time.Millisecond
client3 := cfg.MustBuild()
```

### HTTP 服务器配置（xgin 示例）

`xgin` 与 `xhertz` 的配置字段类似，以下以 xgin 为例（完整字段见 `docs/servers.md`）：

| 配置项 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `host` | string | `--host` flag 值 | 监听地址 |
| `port` | int | 9091 | 监听端口 |
| `mode` | string | `release` | Gin 运行模式 |
| `disableMetric` | bool | false | 是否关闭指标中间件 |
| `slowQueryThresholdInMilli` | int64 | 500 | 慢查询阈值（毫秒） |
| `readTimeout` | duration | 0 | 读请求超时（0 不限制） |
| `writeTimeout` | duration | 0 | 写响应超时（0 不限制） |
| `idleTimeout` | duration | 0 | keep-alive 空闲超时（0 不限制） |
| `certFile` / `keyFile` | string | "" | TLS 证书/私钥路径 |
| `shutdownTimeout` | duration | 0 | 优雅停止排空超时（0 沿用 ctx 期限） |
| `disableCORS` | bool | false | 是否关闭默认跨域中间件 |

```toml
[jupiter.server.http]
host = "0.0.0.0"
port = 8080
mode = "debug"
slowQueryThresholdInMilli = 500
readTimeout = "30s"
writeTimeout = "30s"
idleTimeout = "60s"
```

### 日志组件配置

xlog 配置键为 `{prefix}.logger.{name}`（默认 `[jupiter.logger.default]`、`[jupiter.logger.jupiter]`），真实字段如下：

| 配置项 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `dir` | string | `APP_LOG_DIR` | 日志输出目录 |
| `name` | string | jupiter_default.json / jupiter_framework.sys | 日志文件名/logger 名称 |
| `level` | string | info | 日志级别 |
| `addCaller` | bool | true | 是否添加调用者信息 |
| `callerSkip` | int | 0 | 调用者跳过层级 |
| `maxSize` | int | 500 | 单文件最大大小（MB） |
| `maxAge` | int | 1 | 保留天数 |
| `maxBackup` | int | 10 | 最多备份数 |
| `interval` | duration | 24h | 轮转检查间隔（传给 rotate，不是刷盘间隔） |
| `async` | bool | true | 是否启用异步写入 |
| `debug` | bool | false | 是否输出到 stdout（ConsoleEncoder + 彩色级别） |
| `queue` / `queueSleep` | bool / duration | false / 100ms | 预留字段，当前未实现/未生效 |

```toml
[jupiter.logger.default]
dir = "/var/log/myapp"
name = "application.json"
level = "info"
addCaller = true
maxSize = 500
maxAge = 7
maxBackup = 10
interval = "24h"
async = true
debug = false
```

## 配置最佳实践

### 1. 业务配置分层

框架不内置环境分层合并，业务可按环境自行选择配置节或使用不同配置文件：

```toml
[app]
name = "example-service"
version = "1.0.0"

[app.dev]
env = "development"
debug = true

[app.prod]
env = "production"
debug = false
```

### 2. 敏感信息管理

配置系统本身不支持配置加密，也不支持从加密文件加载。敏感信息建议通过环境变量或外部密钥管理注入后，在业务代码中读取/解密（`pkg/util/xcrypto` 提供通用加解密工具，但未与 `pkg/conf` 集成）。

### 3. 配置校验与默认值

框架未内置结构体校验与 `default` tag 注入，需在代码中完成：

- 校验：读取结构体后自行检查必填项/取值；
- 默认值：使用各组件 `DefaultConfig()` 或 `RawConfig()` 提供的默认配置，再按需覆盖字段。

### 4. 环境相关配置

- **开发环境**：可开启 `debug`、`enableAccessLog`，日志级别设为 `debug`；
- **测试环境**：按需开启指标与访问日志；
- **生产环境**：按需开启 `enableMetric`，关闭调试功能。

## 完整配置示例

```toml
# 业务自定义配置
[app]
name = "user-service"
version = "1.0.0"
region = "default"
zone = "default"
env = "development"
debug = true

# HTTP 服务器配置（xgin.StdConfig("http")）
[jupiter.server.http]
host = "0.0.0.0"
port = 8080
mode = "debug"
readTimeout = "30s"
writeTimeout = "30s"
idleTimeout = "60s"
slowQueryThresholdInMilli = 500
disableMetric = false
disableCORS = false

# MySQL 配置（gorm.StdConfig("default")）
[jupiter.database.default]
dsn = "user:password@tcp(localhost:3306)/user_db?charset=utf8mb4&parseTime=True&loc=Local"
debug = false
maxIdleConns = 10
maxOpenConns = 100
connMaxLifetime = "1h"
slowThreshold = "200ms"
detailSql = false
level = "panic"
retry = 2
retryWaitTime = "200ms"
enableMetric = true

# Redis 配置（redis.StdConfig("default")）
[jupiter.redis.default]
addr = ["localhost:6379"]
password = ""
db = 0
poolSize = 10
minIdleConns = 5
dialTimeout = "5s"
readTimeout = "3s"
writeTimeout = "3s"
OnDialError = "error"
slowThreshold = "100ms"
enableMetric = true
enableAccessLog = false

# MeiliSearch 配置（meilisearch.StdConfig("default")）
[jupiter.search.default]
addr = "http://localhost:7700"
apiKey = ""
timeout = "3000ms"
enableMetric = true
enableAccessLog = false
slowThreshold = "1s"

# 日志配置（xlog）
[jupiter.logger.default]
dir = "./logs"
name = "app.json"
level = "info"
addCaller = true
maxSize = 500
maxAge = 7
maxBackup = 10
interval = "24h"
async = true
debug = false

# 框架日志配置
[jupiter.logger.jupiter]
name = "jupiter.sys"
level = "warn"
```

## 环境配置示例

### 开发环境配置

```toml
# Redis 开发环境配置
[jupiter.redis.default]
addr = ["127.0.0.1:6379"]
enableMetric = true
enableAccessLog = true

# GORM 开发环境配置
[jupiter.database.mysql_example]
dsn = "user:password@tcp(localhost:3306)/dev_db?charset=utf8mb4&parseTime=True&loc=Local"
debug = true
enableMetric = true

# MeiliSearch 开发环境配置
[jupiter.search.default]
addr = "http://localhost:7700"
debug = true
enableMetric = true
enableAccessLog = true
```

### 生产环境配置

```toml
# Redis 生产环境配置
[jupiter.redis.default]
addr = ["redis-cluster:6379"]
password = "prod_password"
enableMetric = true
enableAccessLog = false

# GORM 生产环境配置
[jupiter.database.mysql_example]
dsn = "user:password@tcp(mysql-cluster:3306)/prod_db?charset=utf8mb4&parseTime=True&loc=Local"
debug = false
enableMetric = true

# MeiliSearch 生产环境配置
[jupiter.search.default]
addr = "http://meilisearch-cluster:7700"
apiKey = "prod-api-key"
debug = false
enableMetric = true
enableAccessLog = false
slowThreshold = "500ms"
```

## 总结

Jupiter 配置系统通过 `pkg/conf` 提供文件/HTTP 数据源加载、`mapstructure` 解码、变更回调与多数据源扩展能力；各组件通过带 `jupiter.` 默认前缀的配置键读取配置，并分别定义自身的默认值与功能开关。使用时请重点关注配置键前缀、camelCase 键名以及各组件的 `RawConfig` 缺键行为。

## 下一步

- 学习 [服务器组件](./servers.md)
- 探索 [客户端组件](./clients.md)
- 查看 [存储组件](./stores.md)
- 了解 [日志组件](./xlog.md)
