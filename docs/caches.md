# Jupiter 缓存组件

本文档介绍 Jupiter 框架中的各种缓存组件，包括 FreeCache、GolangLRU 等，以及它们的使用方法和配置选项。

## 概述

Jupiter 框架提供了丰富的缓存组件，用于提高应用程序的性能和响应速度。这些缓存组件支持不同的缓存策略和存储后端，可以根据应用需求选择合适的缓存方案。

## FreeCache 缓存

`pkg/cache/xfreecache` 提供两类用法：

- **v1（`pkg/cache/xfreecache`）**：非泛型，存取 `[]byte`，只能通过代码构造，不支持配置文件加载。
- **v2（`pkg/cache/xfreecache/v2`）**：泛型 `cache.Cache[K, V]`，支持 `StdConfig`/`StdNew`，可使用 TOML 配置。

### 基本使用（v1）

```go
import (
    "encoding/json"
    "time"

    "github.com/weijinwen/jupiter/pkg/cache/xfreecache"
)

// 创建 FreeCache 配置（v1 仅支持代码配置）
cfg := xfreecache.Config{
    Size:   256 * xfreecache.MB,  // 缓存容量，最小 512KB
    Expire: 2 * time.Minute,      // 失效时间，不能为 0
    Name:   "default",            // 缓存名称（选填）
}

// 构建缓存实例
cache := cfg.Build()

// 获取并设置缓存数据（v1 存取 []byte，无泛型）
data, err := cache.GetAndSetCacheData("user:1", func() ([]byte, error) {
    // 从数据库加载用户数据
    user, err := getUserFromDB(1)
    if err != nil {
        return nil, err
    }
    return json.Marshal(user)
})
if err != nil {
    panic(err)
}
```

v1 的 `Config` 也可通过 `xfreecache.DefaultConfig()` 获取默认值后修改字段再调用 `Build()`；`Name` 为空时自动生成 `cache-<纳秒时间戳>`。

### 基本使用（v2，泛型）

```go
import (
    "time"

    "github.com/weijinwen/jupiter/pkg/cache/xfreecache/v2"
)

type User struct {
    ID   int
    Name string
    Age  int
}

// 使用标准配置（读取 <configKeyPrefix>.cache.<name>，默认 jupiter.cache.<name>），键和值类型由泛型参数指定
cache := xfreecache.StdNew[int, *User]("default")

// 获取并设置缓存数据
user, err := cache.GetAndSetCacheData("user", 1, func() (*User, error) {
    // 从数据库加载用户数据
    return getUserFromDB(1)
})
if err != nil {
    panic(err)
}

// 也可以使用自定义配置构造
cfg := &xfreecache.Config{
    Expire: 5 * time.Minute,
    Name:   "custom",
}
cache2 := xfreecache.New[int, *User](cfg)

// 或使用默认配置
cfg2 := xfreecache.DefaultConfig()
cache3 := xfreecache.New[int, *User](cfg2)
```

v2 的配置项（键经 `constant.ConfigKey` 自动拼接前缀，默认 `jupiter.`）：

```toml
# v2 的容量读取自 <prefix>.cache.size（默认为 jupiter.cache.size；字符串，支持 KB/MB/GB 等，必须在 512KB~8GB 之间，否则回退 256MB）
[jupiter.cache]
size = "256MB"

# v2 的实例配置读取自 jupiter.cache.<name>
[jupiter.cache.default]
expire = "2m"
disableMetric = false
```

注意：v2 的配置键经 `constant.ConfigKey` 拼接当前前缀（默认 `jupiter.cache.<name>` 与 `jupiter.cache.size`）；`StdConfig` 在配置缺失时仅打印 warn 并使用默认配置。`Config.Name` 由 `StdConfig(name)` 覆盖，不能通过 TOML 设置。未显式设置 `Config.Cache` 时，每个实例会按 `jupiter.cache.size` 各自创建独立的 freecache 实例，不再共享包级缓存。零值（如 `0`、`""`、`nil`）在缓存命中时会原样返回，不再误触发回源。

### 配置选项（v2 TOML）

```toml
[jupiter.cache.default]
# 失效时间，默认 2m（必填，为 0 时 New 会 panic）
expire = "2m"
# metric 上报开关，false 开启，true 关闭，默认开启
disableMetric = false
# 容量不在该表配置，读取顶层 jupiter.cache.size（见上）
```

### Size 常量

```go
const (
    Byte Size = 1
    KB        = 1024 * Byte
    MB        = 1024 * KB
    GB        = 1024 * MB
    TB        = 1024 * GB
)
```

### 注意事项

- v1：缓存容量必须大于等于 `512KB`，`Expire` 不能为 0（当前未校验负值）；没有 8GB 上限校验；单个条目大小需小于缓存容量的 1/1024（受底层 freecache 限制，条目过大时写入会被忽略并记录错误）。
- v2：`Expire` 不能为 0；容量读取 `jupiter.cache.size`，解析失败或不在 `512KB~8GB` 范围内则回退为 256MB；未指定 `Cache` 的每个实例各自创建独立 freecache；零值缓存命中时正确返回。
- v1 与 v2 的包路径不同：`pkg/cache/xfreecache` 与 `pkg/cache/xfreecache/v2`。

## GolangLRU 缓存

### 基本使用

```go
import (
    "time"

    "github.com/weijinwen/jupiter/pkg/cache/xgolanglru"
)

// 使用标准配置创建 LRU 缓存（读取 <configKeyPrefix>.xgolanglru.<name>，默认 jupiter.xgolanglru.<name>）
// 通过泛型支持指定键和值的类型
cache := xgolanglru.StdNew[int, *User]("default")

// 获取并设置缓存数据
user, err := cache.GetAndSetCacheData("user", 1, func() (*User, error) {
    // 从数据库加载用户数据
    return getUserFromDB(1)
})
if err != nil {
    panic(err)
}

// 使用自定义配置创建缓存
config := &xgolanglru.Config{
    Size:   200000,           // 缓存大小，默认 200000
    Expire: 5 * time.Minute,  // 失效时间，直接通过 New 构造时必填
    Name:   "custom",         // 缓存名称
}
cache = xgolanglru.New[int, *User](config)
```

### 配置选项

```toml
# GolangLRU 配置（键为 jupiter.xgolanglru.<name>）
[jupiter.xgolanglru.default]
# 缓存大小，默认 200000
size = 200000
# 失效时间，默认 2m；通过 StdConfig/StdNew 创建时省略该配置不会 panic
expire = "2m"
# metric 上报开关，false 开启，true 关闭，默认开启
disableMetric = false
```

### 配置说明

| 配置项 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `size` | int | 200000（为 0 时在 `New` 中回填） | 缓存条目数量上限 |
| `expire` | duration | 2m | 失效时间；`DefaultConfig`/`StdConfig` 默认 2m，直接 `New(&Config{})` 且 `Expire` 为 0 时 panic |
| `disableMetric` | bool | false | 是否禁用指标上报 |
| `name` | string | "default" | 缓存名称，由 `StdConfig`/`StdNew` 的 name 参数设置，TOML 不可配置 |

### 注意事项

- `StdConfig`/`StdNew` 从 `DefaultConfig()`（`Expire=2m`）起步并经 `constant.ConfigKey` 读取 `<prefix>.xgolanglru.<name>`，配置缺失时仅打印 warn，不会 panic；零值缓存命中时正确返回。
- 直接使用 `xgolanglru.New(&xgolanglru.Config{})` 时必须显式设置 `Expire > 0`，否则 panic。
- 缓存大小默认为 200000 条目；支持泛型，可指定键和值的类型。
- 过期时间在缓存实例级别由 `Expire` 统一指定，不能按单次写入单独设置。

## 缓存最佳实践

### 1. 缓存键设计

合理设计缓存键：

```go
// 使用命名空间
userKey := fmt.Sprintf("user:%d", userID)
productKey := fmt.Sprintf("product:%d", productID)

// 使用层级结构
userProfileKey := fmt.Sprintf("user:%d:profile", userID)
userOrdersKey := fmt.Sprintf("user:%d:orders", userID)

// 使用版本号
userKeyV1 := fmt.Sprintf("user:v1:%d", userID)
userKeyV2 := fmt.Sprintf("user:v2:%d", userID)
```

### 2. 缓存过期策略

过期时间由创建缓存时的 `Config.Expire` 统一指定，没有 `Set(key, value, ttl)` 这类按次设置过期时间的 API；如需不同 TTL，请创建多个 `Expire` 不同的缓存实例。泛型缓存（v2 / xgolanglru）只提供以下接口方法：

```go
// 读取并回源写入（key 为命名空间，id 为条目 ID）
user, err := cache.GetAndSetCacheData("user", userID, func() (*User, error) {
    return getUserFromDB(userID)
})

// 仅读取（未命中返回零值）
cached := cache.GetCacheValue("user", userID)

// 仅写入
err = cache.SetCacheValue("user", userID, func() (*User, error) {
    return getUserFromDB(userID)
})

// 批量版本
users, err := cache.GetAndSetCacheMap("user", []int{1, 2}, func(ids []int) (map[int]*User, error) {
    return getUsersFromDB(ids)
})
```

缓存雪崩防护可通过给不同缓存实例设置不同的 `Expire` 时长，或在业务层错开回源时间实现。

### 3. 缓存穿透防护

防止缓存穿透（以下示例使用泛型缓存，变量类型与 `xgolanglru.StdNew[int, *User]` 或 v2 `xfreecache.StdNew[int, *User]` 一致）：

```go
func getUserByID(userID int) (*User, error) {
    // 尝试从缓存获取，未命中时回源并写入缓存
    user, err := cache.GetAndSetCacheData("user", userID, func() (*User, error) {
        // 从数据库获取
        user, err := getUserFromDB(userID)
        if err != nil {
            return nil, err
        }
        return user, nil
    })
    if err != nil {
        return nil, err
    }
    return user, nil
}
```

## 总结

Jupiter 框架提供了丰富的缓存组件，支持不同的缓存策略和存储后端。合理使用这些缓存组件，可以显著提高应用程序的性能和响应速度。

## 下一步

- 了解 [工具函数](./utils.md)
- 学习 [Worker 命令执行](./worker.md)
- 探索 [日志组件](./xlog.md)
- 查看 [配置系统](./config.md)
