# Jupiter 存储组件

本文档介绍 Jupiter 框架中的各种存储组件，包括 GORM、MongoDB、MeiliSearch、Elasticsearch 等，以及它们的使用方法和配置选项。

## 概述

Jupiter 框架提供了丰富的存储组件，用于与各种数据库进行交互。这些存储组件封装了连接管理、事务处理、查询构建等功能，简化了数据库操作。框架提供了统一的配置和接口，使开发者可以轻松地使用各种存储组件。

## GORM 存储

### 基本使用

```go
// 创建 GORM 数据库连接
// MustBuild 每次新建连接；MustSingleton 按配置名复用单例
db := gorm.StdConfig("mysql").MustBuild()

// 定义模型
type User struct {
    ID   uint   `gorm:"primaryKey"`
    Name string `gorm:"size:100;not null"`
    Age  int    `gorm:"not null"`
    CreatedAt time.Time
    UpdatedAt time.Time
}

// 创建表
err := db.AutoMigrate(&User{})
if err != nil {
    panic(err)
}

// 插入数据
user := User{Name: "John", Age: 30}
result := db.Create(&user)
if result.Error != nil {
    panic(result.Error)
}

// 查询数据
var users []User
result = db.Find(&users)
if result.Error != nil {
    panic(result.Error)
}
for _, user := range users {
    fmt.Printf("用户: %s, 年龄: %d\n", user.Name, user.Age)
}
```

### 版本化迁移

`AutoMigrate` 只负责结构同步，不记录版本。Jupiter 在 `pkg/store/gorm` 内置了基于 [pressly/goose](https://github.com/pressly/goose) 的 SQL 文件迁移与统一命令。迁移文件按 goose 规范命名为 `<版本号>_<描述>.sql`（如 `202612170001_init.sql`），已执行版本记录在 `goose_db_version` 表，再次执行会自动跳过：

```go
package main

import (
    "os"

    "github.com/weijinwen/jupiter"
    "github.com/weijinwen/jupiter/pkg/store/gorm"
)

func main() {
    app, err := jupiter.New()
    if err != nil {
        panic(err)
    }

    // 按配置名注册 SQL 迁移目录，name 对应 [jupiter.database.<name>]
    // 也可以使用 embed.FS 配合 fs.Sub 读取内嵌的迁移文件
    if err := gorm.AddSQLMigrations("mysql", os.DirFS("database")); err != nil {
        panic(err)
    }

    // 统一入口：app serve / app migration:run / app migration:status / app run <task>
    if err := app.Run(); err != nil {
        panic(err)
    }
}
```

也可以不在代码中注册，直接在数据库配置里设置 `migrationDir` 自动启用迁移：

```toml
[jupiter.database.mysql]
dsn = "root:secret@tcp(127.0.0.1:3306)/mysql?charset=utf8mb4&parseTime=True&loc=Local"
# 迁移目录（相对路径基于进程工作目录）；配置后无需调用 AddSQLMigrations
migrationDir = "database"
# 迁移历史记录表名，默认 goose_db_version
migrationTable = "goose_db_version"
# 是否启用迁移锁，默认 true（MySQL 表锁 / PostgreSQL 会话锁）
migrationLock = true
# 是否输出每条迁移日志，默认 true
migrationVerbose = true
# 是否允许补跑版本号更早但尚未执行的迁移，默认 false
migrationAllowOutOfOrder = false
# SQL 风险检查可选 off（默认）、warn 或 block
migrationLint = "warn"
```

多数据源（例如多个 MySQL、多个 PostgreSQL 或混合使用）时，为每个数据源配置独立配置名和 `migrationDir`：

```toml
[jupiter.database.mysql]
dsn = "root:secret@tcp(127.0.0.1:3306)/mysql?charset=utf8mb4&parseTime=True&loc=Local"
migrationDir = "database/mysql"

[jupiter.database.postgres]
dsn = "postgres://user:password@localhost:5432/app?sslmode=disable"
migrationDir = "database/postgres"

[jupiter.database.order_mysql]
dsn = "root:secret@tcp(127.0.0.1:3306)/order?charset=utf8mb4&parseTime=True&loc=Local"
migrationDir = "database/order_mysql"
```

每个数据源的迁移文件互不共享（MySQL 与 PostgreSQL 的 DDL 语法不同），各自维护自己的版本表；方言由 DSN 自动识别（支持 `mysql`、`postgres`、`sqlite`）。

SQL 迁移文件示例（`database/202612170001_init.sql`）：

```sql
-- +goose Up
CREATE TABLE IF NOT EXISTS `users` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `name` varchar(50) NOT NULL DEFAULT '',
  PRIMARY KEY (`id`)
);

-- +goose Down
DROP TABLE `users`;
```

统一命令（子命令入口）：

```bash
# 启动服务（不会自动执行迁移，部署时先执行 migration:run）
./app --config=config.toml serve

# 创建文件，填好 Up 和可选的 Down 后再校验
./app --config=config.toml migration:create create_users mysql
./app --config=config.toml migration:validate mysql

# 只读预览，可以一次指定多个数据源
./app --config=config.toml migration:plan mysql postgres

# 执行所有数据源未执行的 SQL 迁移文件（已执行的自动跳过）
./app --config=config.toml migration:run

# 按配置名筛选，只迁移指定数据源（多个配置名用空格分隔）
./app --config=config.toml migration:run mysql postgres

# 查看迁移状态：applied / pending（同样支持按配置名筛选，不传则查看全部）
./app --config=config.toml migration:status
./app --config=config.toml migration:status mysql

# 执行自定义 worker 任务
./app --config=config.toml run send-email

# 兼容旧写法
./app --config=config.toml --cmd=send-email
```

#### 迁移命令

14 个内置迁移命令均通过 `worker.RegisterCLI` 注册。governor、`RunOnce` 和定时配置无法执行它们。下表中 `<库名>` 要求显式指定一个数据源，`[库名...]` 可选多个，省略即处理全部已注册数据源。发布脚本应显式指定库名并检查退出码。

| 命令 | 行为 |
| --- | --- |
| `migration:create <描述> <库名>` | 在配置的 `migrationDir` 生成 UTC 时间戳开头的 SQL 模板。描述以英文字母开头，后续允许字母、数字和下划线。拒绝同名描述，遇到同秒版本号则顺延。 |
| `migration:validate [库名...]` | 离线检查文件名、版本冲突、非空 Up、Goose 注解、语句结束分号和语句块配对。空模板需要先填入 SQL。 |
| `migration:lint [库名...]` | 离线检查各文件的 Up、Down，输出文件、方向、风险等级及原因。 |
| `migration:rollback-plan [版本] <库名>` | 只读预览最近一次回滚，指定版本时预览降至该版本的全部步骤。 |
| `migration:repair <版本> <批次号> <库名> confirm-retry` | 核实并手动恢复后解除对应脏状态，记录审计。不会执行迁移文件或变更版本号。 |
| `migration:plan [库名...]` | 读取数据库版本历史和校验和，按版本展示 `pending`、`applied`、`unverified`。不建表、不加迁移锁、不执行文件内容。 |
| `migration:status [库名...]` | 查询每个文件的执行状态与执行时间，继续兼容原有输出。 |
| `migration:run [库名...]` | 先预检全部选中数据源，再逐库执行，记录新版本校验和。 |
| `migration:up-to <版本> <库名>` | 升级到指定的文件版本，包含该版本。目标不能低于当前最高版本。 |
| `migration:rollback <库名>` | 撤销最后实际应用的一个版本，乱序补跑时它可能小于最高版本。没有可撤销版本时报错。 |
| `migration:down-to <版本> <库名>` | 保留已应用的目标版本，撤销更高版本。传 0 表示全部撤销，仅适用于无基线的库。 |
| `migration:baseline <版本> <库名>` | 为已有业务库登记截至该版本的全部文件及校验和，不执行文件中的 SQL。 |
| `migration:version [库名...]` | 只读查询最高已应用版本，未初始化显示 0。 |
| `migration:history [batch=<批次号>] [库名...]` | 只读查询各库的审计记录，按写入顺序倒序显示。可按批次号筛选。 |

`create`、`validate` 和 `lint` 自身不打开数据库连接。应用自行注册的初始化逻辑仍会执行。显式注册的 `fs.FS`（包括内嵌文件）可以校验、预览及执行，创建文件需在其源码目录进行。校验检查文件结构，具体 SQL 方言和执行权限仍需在目标环境验证。

#### 风险检查与回滚预览

```bash
./app --config=config.toml migration:lint mysql
./app --config=config.toml migration:rollback-plan mysql
./app --config=config.toml migration:rollback-plan 1 mysql
```

`migrationLint` 配置在对应的 `[jupiter.database.<name>]` 下，也可用 `gorm.WithSQLMigrationLint("block")` 覆盖。显式调用 `lint` 时始终扫描两个方向，`block` 遇到高风险返回非零。执行迁移时，`off` 跳过风险检查，`warn` 记录告警，`block` 额外拦截高风险操作。执行前只检查本次实际选中的方向和文件，Down 中的 DROP 不阻止正常升级。基线登记不执行文件。

- 高风险包括 `DROP`、`TRUNCATE`、没有同层 `WHERE` 的 `DELETE` 或 `UPDATE`、MySQL 可执行注释。中风险包括 `ALTER` 和 `RENAME`。
- 这是词法检查，不能判断条件是否恒真，也无法完整分析动态 SQL、存储过程、方言扩展和环境变量展开。检查通过后仍需核对实际影响。
- 回滚预览按版本历史的实际逆序列出版本、文件名、风险和原始 Down 内容，保留 Goose 语句块，不展开环境变量。省略目标等同预览 `rollback`，指定目标等同预览 `down-to`。预览沿用校验和、基线、乱序和 Down 完整性检查，不加锁、不建表、不执行文件。正式操作会重新预检。请限制含业务 SQL 的预览输出的可见范围。

#### 迁移中断与恢复

写入命令会创建 `<迁移历史表>_dirty` 和 `<迁移历史表>_baseline`，升级时需预留建表权限。框架在执行 `NO TRANSACTION` 文件和所有 MySQL 文件前写入保护标记，以覆盖 MySQL DDL 隐式提交的情况。成功登记版本、校验和及审计后解除标记。失败、中断、甚至登记标记后还没开始执行就退出，都可能留下标记。普通 SQLite、PostgreSQL 事务文件失败时沿用事务回滚。

1. `migration:status` 或 `migration:plan` 可查看标记中的版本、方向和批次号。存在标记时，新的升降级和基线登记会被拒绝。执行中的批次也可能显示此标记，先确认没有迁移进程仍在运行。
2. 暂停并发发布，结合 `migration:history batch=<批次号> <库名>`、数据库实际结构、业务数据及版本记录检查已执行范围。先备份，人工恢复到该文件执行前的状态。若实际状态不明或元数据不一致，保留标记并排查。
3. 确认可以重试后才使用 `migration:repair <版本> <批次号> <库名> confirm-retry`。版本和批次必须完全匹配。该命令在同一事务中清除标记并向原批次追加 `repair` 审计，不撤销 SQL、不标记版本成功、不自动重跑。重新预览后再单独执行所需命令。SQLite 或禁用迁移锁时尤其要确保独占操作。

#### 版本升降与已有数据库接入

假设目录中有 `1_init.sql`、`2_index.sql`、`3_orders.sql`，可在测试库按以下顺序验证。

```bash
./app --config=config.toml migration:up-to 2 mysql
./app --config=config.toml migration:version mysql
./app --config=config.toml migration:rollback mysql  # 撤销 2，保留 1
./app --config=config.toml migration:run mysql       # 重新应用 2，再应用 3
./app --config=config.toml migration:down-to 1 mysql # 撤销 3 和 2
./app --config=config.toml migration:history mysql
```

降级会执行文件的 `-- +goose Down`，可能删除业务数据。执行前应备份并检查相关 SQL。框架提前检查整段降级范围，缺少 Down 或仅有注释时拒绝执行。若乱序历史使 Goose 无法按倒序到达目标，先核对历史并逐次使用 `rollback`。基线建立后实际补跑的低版本可以用 `rollback` 单独撤销，基线中登记的版本仍受保护。成功降级会移除对应版本及校验和，保留审计记录。每个文件独立提交，中途失败时已完成的步骤仍生效。

对于**已经具备前两个版本结构和数据**、尚未登记非零版本的库，核对实际结构后可单独执行 `./app --config=config.toml migration:baseline 2 mysql`。框架不会比对业务表与 SQL 的语义，也不会建业务表。它在一个事务中登记 1、2 的版本、当前文件校验和及基线审计。此后 `run` 只应用剩余版本。不能覆盖已有非零版本、回滚基线或降至基线以下。基线中的各个版本会在同一事务内写入独立的 `<迁移历史表>_baseline` 表。降级时同时检查独立记录与旧版成功审计。升级时首次正常写入迁移会从现有成功审计补录旧基线，建议先核实补录结果再清理审计。旧审计已经丢失且尚无独立记录时，框架无法推断历史基线。请保留基线文件并备份元数据表。空白业务库请直接使用 `run`。

#### 批次与审计

写入命令自动维护 `<迁移历史表>_audit`（默认 `goose_db_version_audit`），除 `repair` 沿用原批次外，每次调用分配一个 `batch_id`，同一次 `run` 选中的多个库共用此编号。可将日志或 `history` 中的编号代入 `./app --config=config.toml migration:history batch=实际批次号 mysql postgres`，查看同次发布的各库结果。

- 每条记录包含版本、文件、SHA-256、方向（`up` / `down` / `baseline` / `repair`）、结果、耗时、错误、主机、`pkg.AppVersion()` 以及 Unix 毫秒时间。成功耗时从准备执行或上次写完审计计至本次登记版本，包含框架开销。
- 成功记录与版本和校验和共同写入。单个文件执行失败后，在独立的 5 秒时限内尝试记录失败，错误信息最多 4096 个字符。数据库不可写时返回审计错误和原错误。错误可能含业务信息，应限制审计表的读取权限。
- 预检失败、无需执行的版本和引入审计前的旧记录不会生成执行审计。历史查询无需读取迁移文件，不会自动建表。旧版本的应用状态仍可通过 `status` 查看。

#### 已执行文件的校验和

`migration:run` 自动创建 `<迁移历史表>_checksums`（默认 `goose_db_version_checksums`），通过 Goose 的连接记录版本号和原始文件字节的 SHA-256。新表需要建表权限。自定义历史表支持可选的 schema 前缀，名称使用字母、数字和下划线，表名部分最长 53 个字符。建议为 SQL 文件统一换行符，已发布版本需要变更时新增迁移文件。

- 旧版已执行记录没有原始校验和，预览显示 `unverified`，不会用当前文件补写历史校验和。
- 预览和执行发现已执行文件缺失、校验和不符、孤立校验记录或默认禁止的低版本补跑时会返回错误。开启 `migrationAllowOutOfOrder` 后，预览将低版本补跑标为 `pending out-of-order`。
- 所有目标通过预检后才开始写入，执行前还会核对文件清单。迁移目录应避免混入带版本号的 Go 迁移文件。已有版本表必须以版本 0 开始，空表和重复版本会导致预检失败。版本、校验和及审计的单行写入必须恰好影响一行，触发器静默跳过写入也会报错。
- 预检不提供跨库事务。`NO TRANSACTION` 文件执行后，框架单独用一个事务更新版本号、校验和及成功审计。若记录失败，已执行的 SQL 仍可能生效。重试前请核查业务数据，MySQL 隐式提交的 DDL 也需留意。

#### 相关 API

- `gorm.WriteSQLMigrationLint(ctx, w, names...)` 离线输出 SQL 风险。
- `gorm.WriteSQLRollbackPlan(ctx, w, name, to...)` 预览最近一次回滚或传入一个 `int64` 目标版本。
- `gorm.RepairSQLMigration(ctx, name, version, batch)` 解除已人工核实的指定版本和批次的保护标记，调用方负责确认可重试。
- `gorm.CreateSQLMigration(name, description string) (string, error)` 返回创建的文件路径。Go 接口先传库名，命令行先传描述。
- `gorm.ValidateSQLMigrations(ctx, names ...string) error` 离线校验迁移文件。
- `gorm.WriteSQLMigrationPlan(ctx, w, names ...string) error` 将预览写入 `io.Writer`。
- `gorm.UpToSQLMigration(ctx, name, version)`、`gorm.DownToSQLMigration(ctx, name, version)` 和 `gorm.BaselineSQLMigrations(ctx, name, version)` 接收单个库名和 `int64` 版本号，返回 `error`。命令行参数顺序为版本号在前、库名在后。
- `gorm.RollbackSQLMigration(ctx, name) error` 撤销最近应用的一次迁移。
- `gorm.WriteSQLMigrationVersion(ctx, w, names...)`、`gorm.WriteSQLMigrationHistory(ctx, w, names...)` 和 `gorm.WriteSQLMigrationBatch(ctx, w, batchID, names...)` 将结果写到 `io.Writer`，返回汇总错误。
- `gorm.AddSQLMigrations(name string, fsys fs.FS, opts ...gorm.SQLMigrationOption) error`：按数据库配置名注册 SQL 迁移文件系统（`os.DirFS`、`embed.FS` + `fs.Sub` 均可）。数据库名或文件系统为空、选项非法、重复注册同名数据库时返回 error。可选参数优先级高于配置项，可用：
  - `gorm.WithSQLMigrationTableName(name)`：自定义迁移历史表名
  - `gorm.WithSQLMigrationLock(bool)`：是否启用迁移锁
  - `gorm.WithSQLMigrationVerbose(bool)`：是否输出每条迁移日志
  - `gorm.WithSQLMigrationAllowOutOfOrder(bool)`：是否允许补跑乱序迁移
  - `gorm.WithSQLMigrationMySQLLockerOptions(opts...)`：MySQL 表锁参数（`goose lock.TableLockerOption`）
  - `gorm.WithSQLMigrationPostgresSessionLockerOptions(opts...)`：PostgreSQL 会话锁参数（`goose lock.SessionLockerOption`）
- `gorm.RunSQLMigrations(ctx, names ...string)`：执行指定（或所有）已注册数据库中尚未执行的迁移；`names` 为数据源配置名，未知配置名返回 error；显式调用的库函数在没有注册迁移时按无迁移处理。
- `gorm.SQLMigrationStatusAll(ctx, names ...string)`：返回各数据源的 SQL 迁移状态列表（含方言 `Dialect`、目录 `Dir`、执行时间 `AppliedAt` 与单库查询错误 `Error`）；单个数据源失败不会阻塞其他数据源查询。
- `gorm.PrintSQLMigrationStatus(ctx, names ...string)` / `gorm.WriteSQLMigrationStatus(ctx, w, names ...string)`：以文本形式打印迁移状态（包含配置名、方言、目录、applied/pending 汇总及执行时间）。
- `migration:run` 命令在显式注册和 `migrationDir` 配置均为空时返回 error（退出码非 0），避免误判迁移成功；数据库配置缺失、DSN 为空或连接失败时同样返回 error 而不是 panic。

说明：

- 迁移文件按版本号升序执行，已执行的版本会自动跳过；同一版本号在文件系统内必须唯一。
- 文件内可包含多条语句，goose 会自动拆分；支持 `-- +goose NO TRANSACTION`、`-- +goose StatementBegin/StatementEnd` 等注解。
- 默认每次迁移在事务中执行；MySQL DDL 会隐式提交，建议 SQL 写法保持可重试（如 `IF NOT EXISTS`）。
- 多数据源执行顺序：`migration:run` 按配置名升序依次执行，某个数据源失败立即停止，错误中包含失败数据源和未执行数据源列表；修复后重跑，已成功数据源会通过版本表自动跳过。`migration:status` 单库失败会标记该库错误并继续展示其他库，最后返回非零汇总错误。
- 筛选名称按 `[jupiter.database.<name>]` 的 `<name>` 精确匹配，未知名称直接报错；旧写法 `--cmd=migration:run` 等价于不带筛选（全部数据源）。
- `migration:run` 时 MySQL 默认启用 goose 表锁（`goose_lock` 表），PostgreSQL 默认启用会话级 advisory lock，SQLite 默认不启用锁。锁重试默认最长约 5 分钟，可通过 `migrationLock = false` 关闭锁。MySQL 业务连接池上限为 1 时，使用该连接池的 DSN 建立一个临时的双连接池供锁和迁移使用。
- `migration:status` 只读取历史记录和保护标记。历史表不存在时，所有 SQL 文件显示为 `pending`。MySQL DSN 需要设置 `parseTime=true` 以读取表锁租约和迁移执行时间。
- 支持 `mysql`、`postgres`、`sqlite` 三种 GORM 方言。
- 日志与状态输出包含配置名、方言、迁移目录：`database mysql (dialect=mysql, dir=database/mysql): 1 applied, 0 pending`。

### 配置选项

```toml
# MySQL 配置
[jupiter.database.mysql]
# DSN 地址
# MySQL: root:secret@tcp(127.0.0.1:3307)/mysql?timeout=20s&readTimeout=20s
# PostgreSQL: postgres://user:password@host:port/dbname?sslmode=disable
dsn = "root:secret@tcp(127.0.0.1:3306)/mysql?charset=utf8mb4&parseTime=True&loc=Local"
# 调试开关
debug = false
# 最大空闲连接数，默认 10
maxIdleConns = 10
# 最大打开连接数，默认 100
maxOpenConns = 100
# 连接最大存活时间，默认 300s
connMaxLifetime = "300s"
# 拨号超时时间，默认 3s（当前字段未生效）
dialTimeout = "3s"
# 慢日志阈值，默认 500ms
slowThreshold = "500ms"
# 创建连接的错误级别：panic 或 error（当前实现两分支均会 panic）
level = "panic"
# 重试次数，默认 2
retry = 2
# 重试等待时间，默认 200ms
retryWaitTime = "200ms"
# 指标采集开关
enableMetric = false
# 自动使用影子表（当前字段未生效）
autoShadowTable = false
# 慢查询日志中，是否打印包含参数的完整 sql 语句
detailSql = false

# PostgreSQL 配置
# 注意：仅识别 postgres:// 或 postgresql:// 前缀，其余写法会被当作 MySQL
[jupiter.database.postgres]
dsn = "postgres://gorm:password@localhost:9920/gorm?sslmode=disable&TimeZone=Asia/Shanghai"
debug = false
maxIdleConns = 10
maxOpenConns = 100
connMaxLifetime = "300s"
dialTimeout = "3s"
slowThreshold = "500ms"
level = "panic"
retry = 2
retryWaitTime = "200ms"
enableMetric = false
autoShadowTable = false
detailSql = false

# SQLite 配置（纯 Go 驱动 github.com/glebarez/sqlite，无需 CGO）
[jupiter.database.sqlite]
# 支持写法：file:data/app.db?cache=shared、data/app.db、:memory:、:memory:?cache=shared、sqlite://data/app.db
# 底层方言语义遵循 SQLite URI（如 ?_pragma=busy_timeout(5000)）
dsn = "file::memory:?cache=shared"
debug = false
maxIdleConns = 10
maxOpenConns = 100
connMaxLifetime = "300s"
dialTimeout = "3s"
slowThreshold = "500ms"
level = "panic"
retry = 2
retryWaitTime = "200ms"
enableMetric = false
autoShadowTable = false
detailSql = false
```

> **数据库类型识别**：GORM 存储根据 `dsn` 自动选择驱动——`postgres://` / `postgresql://` 走 PostgreSQL；以 `file:`、`sqlite://`、`sqlite3://`、`:memory:` 开头，或以 `.db` / `.db3` / `.sqlite` / `.sqlite3` 结尾时走 SQLite；其余一律按 MySQL 解析（包括 PostgreSQL 的 `host=... user=...` keyword/value 形式，因此 PostgreSQL 必须使用 URL 前缀写法）。
>
> **配置键前缀**：`gorm.StdConfig("mysql")` 实际查找 `jupiter.database.mysql`。缺少 `jupiter.` 前缀时 `RawConfig` 会因 `UnmarshalKey` 失败直接 panic，而不是回落默认值。
>
> **日志与拦截器**：`enableMetric=true` 时记录 `LibHandleCounter` / `LibHandleHistogram` 指标（含成功、错误、耗时，错误类型当前固定为 `mysql`）；`slowThreshold > 0` 且耗时超过阈值时输出慢查询日志，`detailSql=true` 时慢查询日志会绑定参数打印完整 SQL；`debug=true` 等价于调用 `gorm.DB.Debug()`。
>
> **SQLite 并发提示**：SQLite 写操作是串行化的，建议把 `maxOpenConns` 设为较小值（如 1~4），并配合 `?_pragma=busy_timeout(5000)` 减少 `database is locked`；`:memory:` 模式下需 `cache=shared` 且保持连接复用，否则每次取新连接都会得到空库。


### 模型定义

```go
// 注意：Jupiter 的 pkg/store/gorm 只重导出了 DB、Model、ErrRecordNotFound，
// 不导出 DeletedAt。这里的 gorm 指 gorm.io/gorm 包；若同时使用 Jupiter 的 gorm 包装包，
// 请给其中一个起别名（如 gormio "gorm.io/gorm"），并使用 gormio.DeletedAt。

// 基本模型
type User struct {
    ID   uint   `gorm:"primaryKey"`
    Name string `gorm:"size:100;not null"`
    Age  int    `gorm:"not null"`
    CreatedAt time.Time
    UpdatedAt time.Time
    DeletedAt gormio.DeletedAt `gorm:"index"`
}

// 关联模型
type Company struct {
    ID    uint   `gorm:"primaryKey"`
    Name  string `gorm:"size:100;not null"`
    Users []User `gorm:"foreignKey:CompanyID"`
}

type User struct {
    ID        uint     `gorm:"primaryKey"`
    Name      string   `gorm:"size:100;not null"`
    Age       int      `gorm:"not null"`
    CompanyID uint     `gorm:"not null"`
    Company   Company  `gorm:"foreignKey:CompanyID"`
    Roles     []Role   `gorm:"many2many:user_roles;"`
    CreatedAt time.Time
    UpdatedAt time.Time
    DeletedAt gormio.DeletedAt `gorm:"index"`
}

type Role struct {
    ID        uint      `gorm:"primaryKey"`
    Name      string    `gorm:"size:50;not null;uniqueIndex"`
    Users     []User    `gorm:"many2many:user_roles;"`
    CreatedAt time.Time
    UpdatedAt time.Time
}
```

### 查询操作

```go
// 基本查询
var user User
result := db.First(&user, 1) // 查询ID为1的用户
if result.Error != nil {
    panic(result.Error)
}

// 条件查询
var users []User
result = db.Where("age > ?", 18).Find(&users)
if result.Error != nil {
    panic(result.Error)
}

// 复杂查询
result = db.Where("name LIKE ? AND age BETWEEN ? AND ?", "%John%", 20, 30).Find(&users)
if result.Error != nil {
    panic(result.Error)
}

// 结构体查询
result = db.Where(&User{Name: "John", Age: 30}).First(&user)
if result.Error != nil {
    panic(result.Error)
}

// Map查询
result = db.Where(map[string]interface{}{"name": "John", "age": 30}).First(&user)
if result.Error != nil {
    panic(result.Error)
}

// 原生SQL查询
result = db.Raw("SELECT * FROM users WHERE name = ?", "John").Scan(&user)
if result.Error != nil {
    panic(result.Error)
}
```

### 更新操作

```go
// 更新单个字段
result := db.Model(&User{}).Where("id = ?", 1).Update("name", "John Doe")
if result.Error != nil {
    panic(result.Error)
}

// 更新多个字段
result = db.Model(&User{}).Where("id = ?", 1).Updates(User{Name: "John Doe", Age: 35})
if result.Error != nil {
    panic(result.Error)
}

// 使用Map更新
result = db.Model(&User{}).Where("id = ?", 1).Updates(map[string]interface{}{"name": "John Doe", "age": 35})
if result.Error != nil {
    panic(result.Error)
}

// 更新选中字段
result = db.Model(&User{}).Select("name").Where("id = ?", 1).Updates(User{Name: "John Doe"})
if result.Error != nil {
    panic(result.Error)
}

// 忽略字段
result = db.Model(&User{}).Omit("age").Where("id = ?", 1).Updates(User{Name: "John Doe", Age: 35})
if result.Error != nil {
    panic(result.Error)
}
```

### 删除操作

```go
// 删除记录
result := db.Delete(&User{}, 1) // 删除ID为1的用户
if result.Error != nil {
    panic(result.Error)
}

// 条件删除
result = db.Where("age < ?", 18).Delete(&User{})
if result.Error != nil {
    panic(result.Error)
}

// 软删除
result = db.Delete(&user) // 软删除，设置DeletedAt字段
if result.Error != nil {
    panic(result.Error)
}

// 永久删除
result = db.Unscoped().Delete(&user) // 永久删除
if result.Error != nil {
    panic(result.Error)
}
```

### 事务处理

```go
// 自动事务
err := db.Transaction(func(tx *gorm.DB) error {
    // 在事务中执行操作
    if err := tx.Create(&User{Name: "John", Age: 30}).Error; err != nil {
        return err
    }
    
    if err := tx.Create(&User{Name: "Jane", Age: 25}).Error; err != nil {
        return err
    }
    
    return nil
})
if err != nil {
    panic(err)
}

// 手动事务
tx := db.Begin()
defer func() {
    if r := recover(); r != nil {
        tx.Rollback()
        panic(r)
    }
}()

// 在事务中执行操作
if err := tx.Create(&User{Name: "John", Age: 30}).Error; err != nil {
    tx.Rollback()
    panic(err)
}

if err := tx.Create(&User{Name: "Jane", Age: 25}).Error; err != nil {
    tx.Rollback()
    panic(err)
}

// 提交事务
if err := tx.Commit().Error; err != nil {
    panic(err)
}
```

### 钩子函数

```go
type User struct {
    ID   uint   `gorm:"primaryKey"`
    Name string `gorm:"size:100;not null"`
    Age  int    `gorm:"not null"`
    CreatedAt time.Time
    UpdatedAt time.Time
}

// 创建前钩子
func (u *User) BeforeCreate(tx *gorm.DB) error {
    // 验证数据
    if u.Name == "" {
        return errors.New("名称不能为空")
    }
    if u.Age < 0 || u.Age > 120 {
        return errors.New("年龄必须在0-120之间")
    }
    return nil
}

// 创建后钩子
func (u *User) AfterCreate(tx *gorm.DB) error {
    // 记录日志
    fmt.Printf("用户 %s 创建成功\n", u.Name)
    return nil
}

// 更新前钩子
func (u *User) BeforeUpdate(tx *gorm.DB) error {
    // 验证数据
    if u.Name == "" {
        return errors.New("名称不能为空")
    }
    if u.Age < 0 || u.Age > 120 {
        return errors.New("年龄必须在0-120之间")
    }
    return nil
}

// 更新后钩子
func (u *User) AfterUpdate(tx *gorm.DB) error {
    // 记录日志
    fmt.Printf("用户 %s 更新成功\n", u.Name)
    return nil
}
```

## MongoDB 存储

### 基本使用

```go
// 创建 MongoDB 连接
client := mongox.StdConfig("default").Build()

// 获取集合
collection := client.Database("testdb").Collection("users")

// 定义文档结构
type User struct {
    ID   primitive.ObjectID `bson:"_id,omitempty"`
    Name string             `bson:"name"`
    Age  int                `bson:"age"`
    CreatedAt time.Time      `bson:"created_at"`
    UpdatedAt time.Time      `bson:"updated_at"`
}

// 插入文档
user := User{
    Name: "John",
    Age:  30,
    CreatedAt: time.Now(),
    UpdatedAt: time.Now(),
}
result, err := collection.InsertOne(context.Background(), user)
if err != nil {
    panic(err)
}
fmt.Printf("插入ID: %v\n", result.InsertedID)

// 查询文档
var resultUser User
err = collection.FindOne(context.Background(), bson.M{"name": "John"}).Decode(&resultUser)
if err != nil {
    panic(err)
}
fmt.Printf("用户: %s, 年龄: %d\n", resultUser.Name, resultUser.Age)
```

### 配置选项

```toml
# MongoDB 配置
[jupiter.mongo.default]
# DSN 地址（必填）
dsn = "mongodb://localhost:27017"
# Socket 超时时间，默认 5s
socketTimeout = "5s"
# 连接池大小（最大连接数），默认 100
poolLimit = 100

# 副本集配置
[jupiter.mongo.replica_set]
dsn = "mongodb://localhost:27017,localhost:27018,localhost:27019/?replicaSet=rs0"
socketTimeout = "5s"
poolLimit = 100

# 分片集群配置
[jupiter.mongo.sharded_cluster]
dsn = "mongodb://mongos1:27017,mongos2:27017,mongos3:27017"
socketTimeout = "5s"
poolLimit = 100
```

> **配置键与构建行为**：`mongox.StdConfig("default")` 实际查找 `jupiter.mongo.default`，缺少 `jupiter.` 前缀会直接 panic。`socketTimeout` 或 `poolLimit` 为 0 时 `Build()` 也会 panic。`Build()` 仅调用 `mongo.Connect`，不会 ping 或校验连通性；包内未封装 `Close`/`Disconnect`，需要自行持有 `*mongo.Client` 并调用 `Disconnect`。`/debug/mongo/stats` 路由注册在 `net/http` 的 `DefaultServeMux`，不在 governor 的 mux 上。

### 查询操作

```go
// 基本查询
var user User
err := collection.FindOne(context.Background(), bson.M{"name": "John"}).Decode(&user)
if err != nil {
    panic(err)
}

// 条件查询
cursor, err := collection.Find(context.Background(), bson.M{"age": bson.M{"$gt": 18}})
if err != nil {
    panic(err)
}
defer cursor.Close(context.Background())

var users []User
for cursor.Next(context.Background()) {
    var user User
    if err := cursor.Decode(&user); err != nil {
        panic(err)
    }
    users = append(users, user)
}

// 复杂查询
filter := bson.M{
    "age": bson.M{"$gte": 18, "$lte": 30},
    "name": bson.M{"$regex": primitive.Regex{Pattern: "^J", Options: "i"}},
}
cursor, err = collection.Find(context.Background(), filter)
if err != nil {
    panic(err)
}
defer cursor.Close(context.Background())

// 排序
opts := options.Find().SetSort(bson.M{"age": 1, "name": 1})
cursor, err = collection.Find(context.Background(), bson.M{}, opts)
if err != nil {
    panic(err)
}
defer cursor.Close(context.Background())

// 分页
skip := (page - 1) * size
opts = options.Find().SetSort(bson.M{"_id": -1}).SetSkip(int64(skip)).SetLimit(int64(size))
cursor, err = collection.Find(context.Background(), bson.M{}, opts)
if err != nil {
    panic(err)
}
defer cursor.Close(context.Background())
```

### 更新操作

```go
// 更新单个文档
filter := bson.M{"name": "John"}
update := bson.M{"$set": bson.M{"age": 35}}
result, err := collection.UpdateOne(context.Background(), filter, update)
if err != nil {
    panic(err)
}
fmt.Printf("匹配文档数: %d, 更新文档数: %d\n", result.MatchedCount, result.ModifiedCount)

// 更新多个文档
filter = bson.M{"age": bson.M{"$lt": 18}}
update = bson.M{"$set": bson.M{"status": "minor"}}
result, err = collection.UpdateMany(context.Background(), filter, update)
if err != nil {
    panic(err)
}
fmt.Printf("匹配文档数: %d, 更新文档数: %d\n", result.MatchedCount, result.ModifiedCount)

// 替换文档
filter = bson.M{"name": "John"}
replacement := User{
    Name: "John Doe",
    Age:  35,
    CreatedAt: time.Now(),
    UpdatedAt: time.Now(),
}
result, err = collection.ReplaceOne(context.Background(), filter, replacement)
if err != nil {
    panic(err)
}
fmt.Printf("匹配文档数: %d, 更新文档数: %d\n", result.MatchedCount, result.ModifiedCount)

// 更新或插入
filter = bson.M{"name": "Alice"}
update = bson.M{"$set": bson.M{"age": 25}}
opts := options.Update().SetUpsert(true)
result, err = collection.UpdateOne(context.Background(), filter, update, opts)
if err != nil {
    panic(err)
}
fmt.Printf("匹配文档数: %d, 更新文档数: %d, 插入ID: %v\n", 
    result.MatchedCount, result.ModifiedCount, result.UpsertedID)
```

### 删除操作

```go
// 删除单个文档
filter := bson.M{"name": "John"}
result, err := collection.DeleteOne(context.Background(), filter)
if err != nil {
    panic(err)
}
fmt.Printf("删除文档数: %d\n", result.DeletedCount)

// 删除多个文档
filter = bson.M{"age": bson.M{"$lt": 18}}
result, err = collection.DeleteMany(context.Background(), filter)
if err != nil {
    panic(err)
}
fmt.Printf("删除文档数: %d\n", result.DeletedCount)
```

### 事务处理

```go
// 开始会话
session, err := client.StartSession()
if err != nil {
    panic(err)
}
defer session.EndSession(context.Background())

// 在事务中执行操作
err = mongo.WithSession(context.Background(), session, func(sc mongo.SessionContext) error {
    // 开始事务
    if err := sc.StartTransaction(); err != nil {
        return err
    }
    
    // 在事务中执行操作
    if _, err := collection.InsertOne(sc, User{Name: "John", Age: 30}); err != nil {
        // 中止事务
        _ = sc.AbortTransaction(sc)
        return err
    }
    
    if _, err := collection.InsertOne(sc, User{Name: "Jane", Age: 25}); err != nil {
        // 中止事务
        _ = sc.AbortTransaction(sc)
        return err
    }
    
    // 提交事务
    if err := sc.CommitTransaction(sc); err != nil {
        return err
    }
    
    return nil
})
if err != nil {
    panic(err)
}
```

## 存储最佳实践

### 1. 连接池配置

合理配置连接池大小：

```go
// GORM 连接池配置
cfg := gorm.StdConfig("mysql")
cfg.MaxOpenConns = 100        // 最大打开连接数
cfg.MaxIdleConns = 10         // 最大空闲连接数
cfg.ConnMaxLifetime = time.Hour // 连接最大生存时间
db := cfg.MustBuild()         // 或 cfg.MustSingleton()

// MongoDB 连接池配置（仅支持最大连接池大小与 socket 超时）
mcfg := mongox.StdConfig("default")
mcfg.PoolLimit = 100
mcfg.SocketTimeout = 5 * time.Second
client := mcfg.Build()
```

### 2. 事务处理

合理使用事务：

```go
// GORM 事务
err := db.Transaction(func(tx *gorm.DB) error {
    // 在事务中执行操作
    if err := tx.Create(&User{Name: "John", Age: 30}).Error; err != nil {
        return err
    }
    
    if err := tx.Create(&User{Name: "Jane", Age: 25}).Error; err != nil {
        return err
    }
    
    return nil
})
if err != nil {
    panic(err)
}

// MongoDB 事务
session, err := client.StartSession()
if err != nil {
    panic(err)
}
defer session.EndSession(context.Background())

err = mongo.WithSession(context.Background(), session, func(sc mongo.SessionContext) error {
    if err := sc.StartTransaction(); err != nil {
        return err
    }
    
    if _, err := collection.InsertOne(sc, User{Name: "John", Age: 30}); err != nil {
        _ = sc.AbortTransaction(sc)
        return err
    }
    
    if _, err := collection.InsertOne(sc, User{Name: "Jane", Age: 25}); err != nil {
        _ = sc.AbortTransaction(sc)
        return err
    }
    
    return sc.CommitTransaction(sc)
})
if err != nil {
    panic(err)
}
```

### 3. 索引优化

合理创建索引：

```go
// GORM 索引
type User struct {
    ID   uint   `gorm:"primaryKey"`
    Name string `gorm:"size:100;not null;index"`
    Age  int    `gorm:"not null;index"`
    Email string `gorm:"size:100;not null;uniqueIndex"`
    CreatedAt time.Time
    UpdatedAt time.Time
}

// MongoDB 索引
indexModel := mongo.IndexModel{
    Keys: bson.M{"name": 1, "age": 1},
    Options: options.Index().SetName("name_age_index"),
}
_, err := collection.Indexes().CreateOne(context.Background(), indexModel)
if err != nil {
    panic(err)
}
```

### 4. 查询优化

优化查询性能：

```go
// GORM 查询优化
var users []User
// 使用 Select 指定字段
result := db.Select("id", "name", "age").Where("age > ?", 18).Find(&users)
if result.Error != nil {
    panic(result.Error)
}

// 使用 Preload 预加载关联
result = db.Preload("Company").Preload("Roles").Find(&users)
if result.Error != nil {
    panic(result.Error)
}

// MongoDB 查询优化
projection := bson.M{"name": 1, "age": 1}
cursor, err := collection.Find(context.Background(), bson.M{"age": bson.M{"$gt": 18}}, options.Find().SetProjection(projection))
if err != nil {
    panic(err)
}
defer cursor.Close(context.Background())
```

## 总结

Jupiter 框架提供了丰富的存储组件，支持多种数据库和搜索引擎。通过统一的配置和接口，简化了数据存储和查询操作。合理使用这些存储组件，可以构建高性能、高可用的数据存储系统。

## 下一步

- 了解 [MeiliSearch 存储](./meilisearch.md)
- 了解 [Elasticsearch 存储](./elasticsearch.md)
- 探索 [缓存组件](./caches.md)
- 查看 [工具函数](./utils.md)
- 学习 [日志组件](./xlog.md)
