# Changelog

## [v1.9.5] - 2026-12-23

- **Worker 支持指定 PostgreSQL schema**。在 `[jupiter.cron.worker]` 中设置 `schema = "ops"`，即可复用 `store` 指定的数据源，将五张 Worker 内部表建在已有的 `ops` schema 中。留空时沿用数据源的 `search_path`。
- 独立部署命令可调用 `cfg.MigrateTaskStore()`，按调度器配置的数据源、表前缀和 schema 建表或升级。已有 Worker 表及数据需要按实际情况迁移到新指定的 schema。详见 [Worker 配置](docs/worker.md#日志存储与任务管理)。

## [v1.9.3] - 2026-12-20

- **SQL 迁移不兼容变更**　移除文件生成、基线登记、手动解除脏状态、指定版本升降级、回滚、回滚预览、版本查询和历史查询的命令及对应 Go API。迁移仅执行待应用文件的 Up。已有版本、校验和与审计记录继续有效，旧基线表不再维护。非事务迁移中断后请按[恢复说明](docs/stores.md#迁移中断与恢复)处理。

## [v1.9.2] - 2026-12-20

> 对比范围：`v1.9.1..v1.9.2`（功能提交 `33b7189`：`8 files changed, 428 insertions(+), 103 deletions(-)`；另含本次 CHANGELOG 更新提交）

### 行为变更与升级注意

- **任一 server 出错时整体停机**：以前只要一个 server 的 `Serve` 返回错误、而其他 server 仍在运行，进程就会挂住，hook 也不执行。现在 `Run` 会自动优雅停止其余 server，执行 `BeforeStop`/`AfterStop` 后再返回原错误（`33b7189`）。
- **`Stop`/`GracefulStop` 返回停止错误**：由原来永远返回 `nil`，改为返回各 server 停止错误的 `errors.Join` 汇总（错误信息带 server 名）；重复调用返回首次停机结果（`33b7189`）。
- **停机后再调用 `Run` 返回 `ErrStopped`**，不再启动 server（`33b7189`）。
- **`Startup` 返回参数解析错误**，且解析失败时不执行传入的 `fns`（`33b7189`）。

### 核心新特性

- **`Application.GracefulStopTimeout`**：可配置信号（SIGINT/SIGTERM）与 server 异常触发的优雅停机超时，零值保持原 3s（`33b7189`）。
- **零值 `Application` 可安全使用**：内部字段惰性初始化，`&Application{}` 直接调用 `Serve`/`Run`/`Stop`/`GracefulStop` 不再 nil panic；`WithDisable(DisableParserFlag)` 可在 `Startup` 前对零值实例生效（原写法写 nil map 会 panic）（`33b7189`）。

### 缺陷修复

- 修复 `Run` 在停机期间收到 server 错误时提前返回、导致 `AfterStop` 清理（如 gorm 关库、日志刷盘）被截断的问题（`33b7189`）。
- 修复 `Stop`/`GracefulStop` 遍历 server 列表与并发 `Serve` 之间的 data race（`33b7189`）。
- `os.Hostname()` 失败时回落 `$HOSTNAME` / `"unknown"`，不再在包 `init` 阶段 panic（`33b7189`）。
- "start server" 日志改为在 `Serve` 前即时打印，`Serve` 出错时单独记录 error 日志，不再在启动失败后仍延迟 1s 打印误导日志（`33b7189`）。

### 文档

- 同步更新 `docs/core.md`、`docs/flag.md`、`docs/servers.md`。

### 完整提交列表

- `33b7189` fix(application): 修复停机流程缺陷并加固零值安全、可配置停机超时
- docs: 补充 v1.9.1 与 v1.9.2 发布说明（CHANGELOG.md）

## [v1.9.1] - 2026-12-20

> 对比范围：`v1.9.0..v1.9.1`（目标提交 `296f12c`，共 2 个提交，`24 files changed, 971 insertions(+), 201 deletions(-)`）

### 行为变更与升级注意

- **governor 改为白名单鉴权**：请求路径经 `path.Clean` 规范化后，仅 `/health` 公开；其余治理端点均需 `AuthToken` 或来自本机 loopback。`/configs`、`/debug/config`、`/debug/env` 默认将敏感键脱敏为 `***`（`296f12c`）。
- **指标标签收敛**：`xgin`/`xhertz` 的 `AID` 请求头超过 64 字节或含 `[a-zA-Z0-9._-]` 以外字符时归为 `"invalid"`，非标准 HTTP Method 归为 `"OTHER"`（`296f12c`）。
- **TLS 最低版本 1.2**：`xgin`/`xhertz` 证书与私钥须成对配置，并在 `net.Listen` 前完成校验加载，避免失败时泄漏端口（`296f12c`）。

### 核心新特性

- **`xgin` 新增 `Config.ReadHeaderTimeout`**（默认 `0` 保持兼容）：构造 `http.Server` 时按 `ReadHeaderTimeout` → `ReadTimeout` → `5s` 兜底，防御 Slowloris（`296f12c`）。
- `xgin`/`xhertz` 的 `Info()` 支持 `ServiceAddress`；WebSocket 默认 `HandshakeTimeout: 10s`、`ReadLimit: 1 MiB`（`296f12c`）。

### 安全边界与缺陷修复

- **governor**：`Config` 打印时脱敏 `AuthToken`；路由表加锁；profiling 采样时长上限 `300s`，符号查询请求体上限 `1 MiB`、响应上限 `4 MiB`；统一 `Content-Type`；`stats` 支持 context 取消（`296f12c`）。
- **xgin/xhertz**：补齐 server 生命周期同步（`started`/`stopped`/`stopOnce`）；对全局 gin mode/writer 与 Hertz `hlog` 加锁；配置快照与 nil logger 兜底；`isBrokenPipe` 改用 `errors.Is`/`errors.As`；panic 堆栈改用 `debug.Stack()`；修正 `"Internal Server Errord"` 拼写（`296f12c`）。
- `pkg/server/init.go` 仅在 `--host` 非空时输出日志（`296f12c`）。

### 依赖与文档

- `pkg/server` 移除对 `github.com/pkg/errors`、`jsoniter`、`io/ioutil` 的使用。
- 同步更新 `docs/servers.md`；新增 v1.9.0 发布说明 `CHANGELOG.md`（`dbc3a15`）。

### 完整提交列表

- `dbc3a15` docs: 新增 v1.9.0 发布说明（CHANGELOG.md）
- `296f12c` feat(server): 加固 governor/xgin/xhertz 安全边界、生命周期同步并优化配置与文档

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
