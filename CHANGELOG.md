# Changelog

## [v1.9.0] - 2026-12-20

> 对比范围：`v1.8.1..v1.9.0`（目标提交 `9ad17b5`，共 9 个提交，`98 files changed, 10764 insertions(+), 1556 deletions(-)`）

### 破坏性变更与升级注意

- **移除 MongoDB（`pkg/store/mongox`）**：移除 `pkg/store/mongox` 组件、`ecode.ModStoreMongo` 常量、直接依赖 `go.mongodb.org/mongo-driver` 及相关文档；`constant.ModuleStoreMongoDB` 改为 `_` 占位以保持后续模块枚举值向后兼容（`a35563b`）。
- **禁用 SQL 迁移 `-- +goose ENVSUB ON`**：`pkg/store/gorm` 迁移预检明确拒绝 `ENVSUB ON`，确保 SHA-256 校验和与风险检查覆盖实际执行的 SQL；自定义迁移表名及 schema 前缀须以英文字母开头（`9ad17b5`）。
- **新增迁移元数据表**：启用 SQL 迁移升级后会自动维护 `<迁移历史表>_checksums`、`_audit`（含 `(batch_id)` 与 `(direction, status)` 索引）、`_baseline` 与 `_dirty` 表，请确保数据库账号具备对应建表/建索引权限（`f5818fc`、`a5b06d9`、`9ad17b5`）。

### 核心新特性

- **GORM SQL 迁移体系完善（`pkg/store/gorm`）**（`f5818fc`、`a5b06d9`、`9ad17b5`）
  - 新增 `migration:up-to`、`migration:rollback`、`migration:down-to`、`migration:baseline`、`migration:version`、`migration:history`（支持 `batch=` 与 `limit=`，默认 200 条）、`migration:lint`、`migration:rollback-plan`、`migration:repair` CLI 命令与对应 Go API。
  - 引入文件 SHA-256 校验和、`verifiedFS` 执行期防篡改、`_dirty` 中断脏状态保护、`_baseline` 基线保护及 `migrationLint`（`off` / `warn` / `block`）高危 SQL 风险检查。
  - 新增 `Config.ConnMaxIdleTime` 配置，落地 `DialTimeout` 探活超时与 `Stage_AfterStop` 优雅关闭。
- **Worker 跨实例任务管理与审计（`pkg/worker`）**（`f5818fc`、`85c981b`、`a5b06d9`）
  - 支持数据库建表模式 `schemaMode`（`auto` / `validate` / `manual`）与显式迁移函数。
  - 支持跨实例任务管理、执行进度上报、日志分批持久化及任务配置变更审计。
- **Redis & Resty 客户端增强（`pkg/client/redis`、`pkg/client/resty`）**（`a175041`）
  - `redis`：新增 Sentinel、TLS 1.2+、高级连接池/协议/集群配置、`WithLogger` / `WithOptions`、`Close()`、泛型 `GetJSONAs[T]` / `GetOrSetJSON[T]`、非阻塞 `ScanKeys`、`DelByPrefix`；分布式锁改用 `EVALSHA` 脚本并新增 `ErrLockNotHeld`、`TTL`、`OnLockLost`（含本地租期兜底）、`WithLockContext`、`DisableRetry`、`DisableAutoRenew`。
  - `resty`：新增连接池/拨号超时/TLS 1.2+/代理/`MaxRedirects`/`AuthScheme`/`WithLogger`/`WithClientHook` 与幂等方法 `DefaultRetryCondition`；`Singleton` 并发安全并在 `Stage_AfterStop` 注册释放空闲连接。
- **MeiliSearch & Elasticsearch 增强（`pkg/store/meilisearch`、`pkg/store/elasticsearch`）**（`a2ff9fe`、`96b8516`）
  - 增强客户端配置、查询构建与批量操作能力（含 Elasticsearch `msearch`）。

### 安全边界与缺陷修复

- **GORM（`9ad17b5`）**
  - 修复 Goose 无锁 `HasPending` 阶段提前写入 `_dirty` 导致并发发布锁死的问题，延迟 `ensure` 至持锁后执行，并为解锁叠加 `5s` 超时。
  - 堵住 `sqlRisks` 反斜杠转义（`\'`）、MySQL `#` 注释与 PostgreSQL `DO $$ ... $$` / `EXECUTE` 绕过风险，减少触发器误报并改进注释/分号校验。
  - 开发模式配置打印对 `DSN` 密码脱敏；收敛拨号指标标签防止凭据泄露与 Prometheus 基数爆炸。
  - 修复 `MustSingleton` 并发竞态、`open()` 原地修改 `gorm.Config`、`bindSQL` 的 PostgreSQL `$n` 覆盖丢失与反向引用问题（并加 UTF-8 截断），以及 MySQL 参数含 `/`（如 `loc=Asia/Shanghai`）、PostgreSQL 带空格引号密码、SQLite 大写前缀等 DSN 解析边界。
- **Redis / Resty / MeiliSearch / Elasticsearch（`a2ff9fe`、`96b8516`、`a175041`）**
  - 修复 `redis.HGetAllStruct` 扫描、Pipeline 指标高基数、`AUTH`/`HELLO` 与配置/代理 URL/日志 URL 凭据脱敏、UTF-8 截断、锁续约与竞争问题。
  - 修复 MeiliSearch 过滤器与传输层锁拷贝/重复关闭、Elasticsearch 查询与批量写入缺陷。

### 依赖与文档

- 升级 Go 直接依赖版本并同步 `go.sum`（`9c93540`）；清理 MongoDB 直接及无用间接依赖（`a35563b`）。
- 同步更新 `docs/stores.md`、`docs/clients.md`、`docs/config.md`、`docs/core.md`、`docs/concepts.md`、`pkg/store/gorm/Readme.md`、`pkg/client/redis/README.md`、`README.md` 与 `AGENTS.md`。

### 完整提交列表

- `f5818fc` feat(gorm,worker): 支持迁移升降级、基线、批次审计与 Worker 建表模式
- `85c981b` feat(worker): 支持跨实例任务管理、执行进度与日志分批持久化
- `a5b06d9` feat(worker/store): 新增任务配置变更审计与SQL迁移风险检查
- `9c93540` chore(deps): 升级 Go 直接依赖版本
- `a2ff9fe` feat(meilisearch): 修复过滤器与传输层缺陷并增强客户端及查询构建能力
- `a35563b` chore(mongox): 移除 MongoDB 存储组件、相关常量、依赖及文档
- `96b8516` feat(elasticsearch): 修复查询与批量写入缺陷并增强客户端及查询构建能力
- `a175041` feat(client): 修复 redis/resty 客户端缺陷并补充哨兵、TLS、连接池与分布式锁能力
- `9ad17b5` feat(gorm): 加固迁移与核心层安全边界并优化连接池、DSN 解析与审计索引
