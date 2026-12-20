# gorm

## 特性

- 全功能 ORM
- 关联 (Has One，Has Many，Belongs To，Many To Many，多态，单表继承)
- Create，Save，Update，Delete，Find 中钩子方法
- 支持 Preload、Joins 的预加载
- 事务，嵌套事务，Save Point，Rollback To Saved Point
- Context、预编译模式、DryRun 模式
- 批量插入，FindInBatches，Find/Create with Map，使用 SQL 表达式、Context Valuer 进行 CRUD
- SQL 构建器，Upsert，数据库锁，Optimizer/Index/Comment Hint，命名参数，子查询
- 复合主键，索引，约束
- Auto Migration
- 自定义 Logger
- 灵活的可扩展插件 API：Database Resolver（多数据库，读写分离）、Prometheus…
- 每个特性都经过了测试的重重考验
- 开发者友好
- 支持 MySQL 和 PostgreSQL 数据库

## 配置说明

### 基本配置

GORM 组件的基本配置项如下：

```toml
[database.mysql_example]
# 数据库连接字符串
dsn = "mysql://user:password@tcp(localhost:3306)/dbname?charset=utf8mb4&parseTime=True&loc=Local"
# 是否启用调试模式
debug = true
# 连接池最大空闲连接数
maxIdleConns = 10
# 连接池最大活跃连接数
maxOpenConns = 100
# 连接最大生命周期
connMaxLifetime = "300s"
# 慢查询阈值，0 表示不记录
slowThreshold = "200ms"
# 是否禁用外键约束
disableForeignKeyConstraintWhenMigrating = false
```

### 功能开关

GORM 组件提供了多个功能开关，可以根据需要启用或禁用特定功能：

```toml
[database.mysql_example]
# 是否启用指标收集
enableMetric = false
# 是否启用链路追踪
enableTrace = false
# 是否启用访问日志
enableAccessLog = false
# 是否启用数据库日志
enableDBLog = false
```

### 完整配置示例

```toml
[database.mysql_example]
dsn = "mysql://user:password@tcp(localhost:3306)/dbname?charset=utf8mb4&parseTime=True&loc=Local"
debug = true
maxIdleConns = 10
maxOpenConns = 100
connMaxLifetime = "300s"
slowThreshold = "200ms"
disableForeignKeyConstraintWhenMigrating = false
enableMetric = true
enableTrace = true
enableAccessLog = true
enableDBLog = true
```

### 代码中使用配置

```go
// 使用默认配置
db := gorm.StdConfig("mysql_example").Build()

// 使用自定义配置
config := &gorm.Config{
    DSN:                                  "mysql://user:password@tcp(localhost:3306)/dbname?charset=utf8mb4&parseTime=True&loc=Local",
    Debug:                                true,
    MaxIdleConns:                         10,
    MaxOpenConns:                         100,
    ConnMaxLifetime:                      300 * time.Second,
    SlowThreshold:                        200 * time.Millisecond,
    DisableForeignKeyConstraintWhenMigrating: false,
    EnableMetric:                         true,
    EnableTrace:                          true,
    EnableAccessLog:                      true,
    EnableDBLog:                          true,
}
db := gorm.Build(config)
```

## 快速入门

### MySQL 示例

```golang
package main

import (
  "github.com/weijinwen/jupiter/pkg/store/gorm"
)

type Product struct {
  gorm.Model
  Code  string
  Price uint
}

func main() {
  // MySQL 配置
  db := gorm.StdNew("mysql_example")

  // 迁移 schema
  db.AutoMigrate(&Product{})

  // Create
  db.Create(&Product{Code: "D42", Price: 100})

  // Read
  var product Product
  db.First(&product, 1) // 根据整形主键查找
  db.First(&product, "code = ?", "D42") // 查找 code 字段值为 D42 的记录

  // Update - 将 product 的 price 更新为 200
  db.Model(&product).Update("Price", 200)
  // Update - 更新多个字段
  db.Model(&product).Updates(Product{Price: 200, Code: "F42"}) // 仅更新非零值字段
  db.Model(&product).Updates(map[string]any{"Price": 200, "Code": "F42"})

  // Delete - 删除 product
  db.Delete(&product, 1)
}
```

### PostgreSQL 示例

```golang
package main

import (
  "github.com/weijinwen/jupiter/pkg/store/gorm"
)

type User struct {
  gorm.Model
  Name  string
  Email string
}

func main() {
  // PostgreSQL 配置
  db := gorm.StdNew("postgres_example")

  // 迁移 schema
  db.AutoMigrate(&User{})

  // Create
  db.Create(&User{Name: "John Doe", Email: "john@example.com"})

  // Read
  var user User
  db.First(&user, 1) // 根据整形主键查找
  db.First(&user, "email = ?", "john@example.com") // 查找 email 字段值为 john@example.com 的记录

  // Update - 将 user 的 name 更新为 Jane Doe
  db.Model(&user).Update("Name", "Jane Doe")
  // Update - 更新多个字段
  db.Model(&user).Updates(User{Name: "Jane Smith", Email: "jane@example.com"}) // 仅更新非零值字段
  db.Model(&user).Updates(map[string]any{"Name": "Jane Smith", "Email": "jane@example.com"})

  // Delete - 删除 user
  db.Delete(&user, 1)
}
```

## 版本化迁移

`AutoMigrate` 不记录迁移版本；需要版本顺序与迁移记录时，推荐使用内置的 SQL 文件迁移与统一命令（基于 [pressly/goose](https://github.com/pressly/goose)）：

```go
import (
  "os"

  "github.com/weijinwen/jupiter/pkg/store/gorm"
)

// 在 main 中按数据库配置名注册 SQL 迁移目录（对应 [jupiter.database.<name>]）
if err := gorm.AddSQLMigrations("mysql_example", os.DirFS("database")); err != nil {
  panic(err)
}
```

也可以不写注册代码，直接在数据库配置中设置 `migrationDir` 自动启用迁移，并可配置 `migrationTable`、`migrationLock`、`migrationVerbose`、`migrationAllowOutOfOrder`：

```toml
[database.mysql_example]
dsn = "mysql://user:password@tcp(localhost:3306)/dbname?charset=utf8mb4&parseTime=True&loc=Local"
# 迁移目录（相对路径基于进程工作目录）
migrationDir = "database"
# 迁移历史表名，默认 goose_db_version
migrationTable = "goose_db_version"
# 是否启用迁移锁，默认 true（MySQL 表锁 / PostgreSQL 会话锁）
migrationLock = true
# 是否输出每条迁移日志，默认 true
migrationVerbose = true
# 是否允许补跑版本号更早但尚未执行的迁移，默认 false
migrationAllowOutOfOrder = false
```

代码注册时也可通过可变参数覆盖配置（优先级更高）：

```go
gorm.AddSQLMigrations("mysql_example", os.DirFS("database"),
  gorm.WithSQLMigrationTableName("goose_db_version"),
  gorm.WithSQLMigrationLock(true),
  gorm.WithSQLMigrationVerbose(true),
  gorm.WithSQLMigrationAllowOutOfOrder(false),
)
```

迁移文件按 goose 规范命名：`<版本号>_<描述>.sql`，例如 `database/202612170001_init.sql`：

```sql
-- +goose Up
CREATE TABLE IF NOT EXISTS `products` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `code` varchar(50) NOT NULL DEFAULT '',
  `price` int unsigned NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`)
);

-- +goose Down
DROP TABLE `products`;
```

统一命令入口：

```bash
./app --config=config.toml serve                       # 启动服务
./app --config=config.toml migration:run               # 执行所有数据源未执行的 SQL 迁移文件
./app --config=config.toml migration:run mysql postgres # 只迁移指定配置名的数据源
./app --config=config.toml migration:status            # 查看所有数据源 applied / pending
./app --config=config.toml migration:status mysql      # 只查看指定数据源
./app --config=config.toml run <task>                  # 执行自定义 worker 任务
```

多数据源（多个 MySQL、多个 PostgreSQL 或混合方言）时，为每个 `[jupiter.database.<name>]` 分别配置 `migrationDir`，例如 `database/mysql`、`database/postgres`，每个数据源独立维护自己的 SQL 与版本表。`run`、`status`、`validate`、`plan`、`version` 和 `history` 省略库名时操作全部已注册数据源。筛选参数按配置名精确匹配，未知名称直接报错。

文件生成使用 `migration:create <描述> <库名>`。指定版本升级、降级和接入已有库分别使用 `migration:up-to <版本> <库名>`、`migration:down-to <版本> <库名>`、`migration:baseline <版本> <库名>`。撤销最近一次迁移使用 `migration:rollback <库名>`。这五个命令均须指定单个数据库。降级会执行 Down，基线只登记版本和校验和，接入前需确认实际结构。

使用 `migration:lint` 离线检查 SQL 风险，`migrationLint` 支持 `off`（默认）、`warn` 和 `block`。`migration:rollback-plan [版本] <库名>` 只读预览 Down。升级后新增 `_baseline` 和 `_dirty` 两张元数据表。遇到脏状态时应先停止并发发布，核查数据库并恢复到执行前状态，再按[恢复说明](../../../docs/stores.md#迁移中断与恢复)操作。

写入命令使用 `<迁移历史表>_audit` 记录执行批次及结果。可通过 `migration:history batch=<批次号>` 跨库查询，详见[迁移命令、基线保护与批次审计](../../../docs/stores.md#迁移命令)。

- 已执行的版本记录在 `goose_db_version` 表（或 `migrationTable` 指定表），再次执行会自动跳过。
- 文件内支持多条语句，goose 会自动拆分；支持 `-- +goose NO TRANSACTION`、`StatementBegin/StatementEnd` 等注解。
- `migration:run` 时 MySQL 默认启用 goose 表锁（`goose_lock` 表），PostgreSQL 默认启用会话级 advisory lock，SQLite 默认不启用锁。MySQL 业务连接池上限为 1 时，使用该连接池的 DSN 建立一个临时的双连接池供锁和迁移使用。
- `migration:status` 只读取历史记录和保护标记。历史表不存在时，所有 SQL 文件显示为 `pending`。MySQL DSN 需要设置 `parseTime=true` 以读取表锁租约和迁移执行时间。
- `migration:run` 按配置名升序执行，失败即停并在错误中列出未执行的数据源；`migration:status` 单库失败不阻塞其他数据源展示，最后返回非零汇总错误。
- 未注册任何迁移（无 `AddSQLMigrations` 且无 `migrationDir` 配置）时，`migration:run` 返回 error 并以非 0 退出码结束；配置缺失或连接失败时返回 error 而不是 panic。
- 支持 `os.DirFS` 或 `embed.FS` + `fs.Sub` 作为迁移文件系统。
- 状态输出（`migration:status`）包含每个数据源的配置名、方言、目录、applied/pending 汇总、版本号、文件名与执行时间，例如：`database mysql (dialect=mysql, dir=database/mysql): 1 applied, 0 pending`。

## 配置说明

### MySQL 配置示例

```toml
[database.mysql_example]
dsn = "mysql://user:password@tcp(localhost:3306)/dbname?charset=utf8mb4&parseTime=True&loc=Local"
debug = true
maxIdleConns = 10
maxOpenConns = 100
connMaxLifetime = "300s"
```

### PostgreSQL 配置示例

```toml
[database.postgres_example]
dsn = "postgres://user:password@localhost:5432/dbname?sslmode=disable"
debug = true
maxIdleConns = 10
maxOpenConns = 100
connMaxLifetime = "300s"
```
