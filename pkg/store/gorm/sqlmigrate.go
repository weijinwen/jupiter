// Copyright 2026 Douyu
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gorm

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	"github.com/pressly/goose/v3/lock"
	"github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/flag"
	"github.com/weijinwen/jupiter/pkg/worker"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// sqlMigrationEntry 单个数据库的显式 SQL 迁移注册项
type sqlMigrationEntry struct {
	fsys fs.FS
	opts []SQLMigrationOption
}

// sqlMigrationRegistry 按数据库配置名维护 SQL 迁移注册信息
type sqlMigrationRegistry struct {
	mu    sync.RWMutex
	items map[string]sqlMigrationEntry
}

var sqlMigrations = &sqlMigrationRegistry{}

func (r *sqlMigrationRegistry) register(name string, entry sqlMigrationEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.items == nil {
		r.items = make(map[string]sqlMigrationEntry)
	}
	if _, exists := r.items[name]; exists {
		return fmt.Errorf("sql migrations already registered for database %s", name)
	}
	r.items[name] = entry
	return nil
}

func (r *sqlMigrationRegistry) get(name string) (sqlMigrationEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.items[name]
	return entry, ok
}

func (r *sqlMigrationRegistry) names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.items))
	for name := range r.items {
		names = append(names, name)
	}
	return names
}

// sqlMigrationOptions 单个数据库的 SQL 迁移行为配置
type sqlMigrationOptions struct {
	lint                         string
	tableName                    string
	verbose                      bool
	lock                         bool
	allowOutOfOrder              bool
	mysqlLockerOptions           []lock.TableLockerOption
	postgresSessionLockerOptions []lock.SessionLockerOption
}

func defaultSQLMigrationOptions() sqlMigrationOptions {
	return sqlMigrationOptions{verbose: true, lock: true}
}

// SQLMigrationOption 配置单个数据库的 SQL 迁移行为
type SQLMigrationOption func(*sqlMigrationOptions) error

// WithSQLMigrationTableName 设置迁移历史记录表名，默认 goose_db_version
func WithSQLMigrationTableName(name string) SQLMigrationOption {
	return func(opts *sqlMigrationOptions) error {
		if name == "" {
			return errors.New("sql migration table name must not be empty")
		}
		opts.tableName = name
		return nil
	}
}

// WithSQLMigrationVerbose 设置是否输出每条 SQL 迁移日志，默认 true
func WithSQLMigrationVerbose(verbose bool) SQLMigrationOption {
	return func(opts *sqlMigrationOptions) error {
		opts.verbose = verbose
		return nil
	}
}

// WithSQLMigrationLock 设置 migration:run 是否启用迁移锁，默认 true
// （MySQL 使用表锁，PostgreSQL 使用会话级 advisory lock）
func WithSQLMigrationLock(enabled bool) SQLMigrationOption {
	return func(opts *sqlMigrationOptions) error {
		opts.lock = enabled
		return nil
	}
}

// WithSQLMigrationAllowOutOfOrder 设置是否允许补跑版本号更早但尚未执行的迁移，默认 false
func WithSQLMigrationAllowOutOfOrder(allow bool) SQLMigrationOption {
	return func(opts *sqlMigrationOptions) error {
		opts.allowOutOfOrder = allow
		return nil
	}
}

// WithSQLMigrationMySQLLockerOptions 设置 MySQL 迁移表锁参数（goose lock.TableLockerOption）
func WithSQLMigrationMySQLLockerOptions(options ...lock.TableLockerOption) SQLMigrationOption {
	copied := append([]lock.TableLockerOption(nil), options...)
	return func(opts *sqlMigrationOptions) error {
		opts.mysqlLockerOptions = copied
		return nil
	}
}

// WithSQLMigrationPostgresSessionLockerOptions 设置 PostgreSQL 迁移会话锁参数
// （goose lock.SessionLockerOption）
func WithSQLMigrationPostgresSessionLockerOptions(options ...lock.SessionLockerOption) SQLMigrationOption {
	copied := append([]lock.SessionLockerOption(nil), options...)
	return func(opts *sqlMigrationOptions) error {
		opts.postgresSessionLockerOptions = copied
		return nil
	}
}

// AddSQLMigrations 为指定数据库注册 SQL 迁移文件系统。
// name 对应 gorm.StdConfig(name) 中的配置名（如 "mysql" 对应 [jupiter.database.mysql]）。
// fsys 通常使用 os.DirFS("database") 或 embed.FS 的子目录。
// 迁移文件需按 goose 规范命名：<版本号>_<描述>.sql，如 202612170001_init.sql。
// 也可不调用本方法，直接在数据库配置中设置 migrationDir。
func AddSQLMigrations(name string, fsys fs.FS, opts ...SQLMigrationOption) error {
	if name == "" {
		return errors.New("sql migrations database name must not be empty")
	}
	if fsys == nil {
		return fmt.Errorf("sql migrations filesystem for database %s must not be nil", name)
	}

	// 提前校验选项，避免到执行迁移时才暴露非法配置
	validation := defaultSQLMigrationOptions()
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(&validation); err != nil {
			return fmt.Errorf("invalid sql migration option for database %s: %w", name, err)
		}
	}

	return sqlMigrations.register(name, sqlMigrationEntry{
		fsys: fsys,
		opts: append([]SQLMigrationOption(nil), opts...),
	})
}

// SQLMigrationStatus 单条 SQL 迁移的状态
type SQLMigrationStatus struct {
	// Version 迁移版本号
	Version int64
	// File 迁移文件名
	File string
	// Applied 是否已执行
	Applied bool
	// AppliedAt 执行时间，未执行时为零值
	AppliedAt time.Time
}

// SQLMigrationStatusResult 单个数据库的 SQL 迁移状态
type SQLMigrationStatusResult struct {
	// Name 数据库配置名
	Name string
	// Dialect 数据库方言（mysql/postgres/sqlite，配置缺失时为 unknown）
	Dialect string
	// Dir 配置的迁移目录（未通过配置 migrationDir 或无法解析时为 -）
	Dir string
	// Migrations 按版本号升序排列的迁移状态
	Migrations []SQLMigrationStatus
	// Dirty 包含正在执行或待人工核实的迁移版本和批次。
	Dirty string
	// Error 查询该数据源失败时的错误信息，成功时为空
	Error string
}

func (config *Config) applySQLMigrationConfig(opts *sqlMigrationOptions) {
	opts.lint = config.MigrationLint
	if config.MigrationTable != "" {
		opts.tableName = config.MigrationTable
	}
	if config.MigrationLock != nil {
		opts.lock = *config.MigrationLock
	}
	if config.MigrationVerbose != nil {
		opts.verbose = *config.MigrationVerbose
	}
	if config.MigrationAllowOutOfOrder {
		opts.allowOutOfOrder = true
	}
}

// configuredSQLMigrationNames 返回通过配置 migrationDir 自动注册迁移的数据库名
func configuredSQLMigrationNames() []string {
	raw := conf.Get(constant.ConfigKey("database"))
	databases, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	names := make([]string, 0)
	for name := range databases {
		var config struct {
			Dir string `toml:"migrationDir"`
		}
		key := constant.ConfigKey("database." + name)
		if err := conf.UnmarshalKey(key, &config, conf.TagName("toml")); err == nil && config.Dir != "" {
			names = append(names, name)
		}
	}
	return names
}

// sqlMigrationNames 返回显式注册与配置自动注册的数据库名并集（升序）
func sqlMigrationNames() []string {
	set := make(map[string]struct{})
	for _, name := range sqlMigrations.names() {
		set[name] = struct{}{}
	}
	for _, name := range configuredSQLMigrationNames() {
		set[name] = struct{}{}
	}
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// selectSQLMigrationNames 根据筛选参数解析要操作的数据源配置名：
// 不传参数时返回全部已注册数据源；传参时按配置名精确匹配，未知名称直接报错。
func selectSQLMigrationNames(requested []string) ([]string, error) {
	available := sqlMigrationNames()
	if len(requested) == 0 {
		return available, nil
	}

	availableSet := make(map[string]struct{}, len(available))
	for _, name := range available {
		availableSet[name] = struct{}{}
	}
	selected := make(map[string]struct{}, len(requested))
	for _, raw := range requested {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, errors.New("empty database name in sql migration filter")
		}
		if _, ok := availableSet[name]; !ok {
			availableText := "none"
			if len(available) > 0 {
				availableText = strings.Join(available, ", ")
			}
			return nil, fmt.Errorf("unknown sql migration database %q (available: %s)", name, availableText)
		}
		selected[name] = struct{}{}
	}

	names := make([]string, 0, len(selected))
	for name := range selected {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// sqlMigrationTarget 单个数据源的迁移解析结果
type sqlMigrationTarget struct {
	name      string
	dialect   string
	dir       string
	fsys      fs.FS
	opts      sqlMigrationOptions
	config    *Config
	configErr error
	files     []migrationFile
	applied   []int64 // 按执行时间倒序，不含版本 0
	change    migrationChange
	batchID   string
	dirty     *dirtyMigration
}

func (t *sqlMigrationTarget) dialectLabel() string {
	if t == nil || t.dialect == "" {
		return "unknown"
	}
	return t.dialect
}

func (t *sqlMigrationTarget) dirLabel() string {
	if t == nil || t.dir == "" {
		return "-"
	}
	return t.dir
}

func (t *sqlMigrationTarget) logFields() []zap.Field {
	return []zap.Field{
		zap.String("database", t.name),
		zap.String("dialect", t.dialectLabel()),
		zap.String("dir", t.dirLabel()),
	}
}

func sqlMigrationDialect(config *Config) string {
	if config == nil || config.DSN == "" {
		return ""
	}
	return string(detectDSNType(config.DSN))
}

// resolveSQLMigration 解析数据库的迁移文件系统与选项：
// 默认值 -> 数据库配置 -> 显式 AddSQLMigrations 选项（显式选项优先级更高）。
func resolveSQLMigration(name string) (*sqlMigrationTarget, error) {
	opts := defaultSQLMigrationOptions()
	config, cfgErr := stdConfigWithError(name)
	if cfgErr == nil {
		config.applySQLMigrationConfig(&opts)
	}

	target := &sqlMigrationTarget{name: name, opts: opts, config: config, configErr: cfgErr}
	if config != nil {
		target.dialect = sqlMigrationDialect(config)
	}

	if entry, ok := sqlMigrations.get(name); ok {
		for _, opt := range entry.opts {
			if opt == nil {
				continue
			}
			if err := opt(&target.opts); err != nil {
				return target, fmt.Errorf("apply sql migration option for database %s: %w", name, err)
			}
		}
		target.fsys = entry.fsys
		if cfgErr != nil {
			return target, fmt.Errorf("resolve sql migration for database %s: %w", name, cfgErr)
		}
		return target, nil
	}

	if cfgErr != nil {
		return target, fmt.Errorf("no sql migrations registered for database %s: %w", name, cfgErr)
	}
	if config.MigrationDir == "" {
		return target, fmt.Errorf("no sql migrations registered for database %s", name)
	}
	target.dir = config.MigrationDir
	target.fsys = os.DirFS(config.MigrationDir)
	return target, nil
}

// migrationFilterArgs 从子命令及其参数中解析按库筛选的数据源配置名。
// 支持 migration:run / migration:status 后直接跟配置名，也兼容 run migration:run <name>。
func migrationFilterArgs(subcommand string, args []string) []string {
	switch subcommand {
	case "migration:lint", "migration:rollback-plan", "migration:repair", "migration:run", "migration:status", "migration:create", "migration:validate", "migration:plan",
		"migration:rollback", "migration:up-to", "migration:down-to", "migration:baseline", "migration:history", "migration:version":
		return args
	case "run":
		if len(args) > 1 {
			return args[1:]
		}
	}
	return nil
}

func migrationCommandFilterArgs() []string {
	return migrationFilterArgs(flag.Subcommand(), flag.SubcommandArgs())
}

// RunSQLMigrations 执行指定（或所有）已注册数据库尚未执行的 SQL 迁移文件。
// names 为空时执行所有已注册数据源，否则按配置名精确筛选；已执行过的版本由 goose 自动跳过。
func RunSQLMigrations(ctx context.Context, names ...string) error {
	selected, err := selectSQLMigrationNames(names)
	if err != nil {
		return err
	}
	if len(selected) == 0 {
		xlog.Jupiter().Info("no sql migrations registered, skip")
		return nil
	}
	return runSQLMigrationsForNames(ctx, selected)
}

// runSQLMigrationsForNames 按配置名升序顺序执行；失败即停并在错误中列出未执行的数据源。
func runSQLMigrationsForNames(ctx context.Context, names []string) error {
	return executeMigrationChange(ctx, names, migrationChange{command: "run"})
}

func executeMigrationChange(ctx context.Context, names []string, change migrationChange) error {
	batch := rand.Text()
	targets := make([]*sqlMigrationTarget, 0, len(names))
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		target, err := planTarget(ctx, name, io.Discard)
		if err != nil {
			if len(names) == 1 {
				return fmt.Errorf("sql migrate database %s: preflight: %w", name, err)
			}
			remaining := append(slices.Clone(names[:i]), names[i+1:]...)
			return fmt.Errorf("sql migrate database %s: preflight: %w; remaining databases not executed: %s", name, err, strings.Join(remaining, ", "))
		}
		target.change, target.batchID = change, batch
		if err := target.validateChange(ctx); err != nil {
			return fmt.Errorf("sql migrate database %s: preflight: %w", name, err)
		}
		if err := target.lintChange(ctx); err != nil {
			return fmt.Errorf("sql migrate database %s: preflight: %w", name, err)
		}
		targets = append(targets, target)
	}
	for i, target := range targets {
		name := target.name
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := runSQLMigrationDatabase(ctx, target); err != nil {
			remaining := names[i+1:]
			if len(remaining) > 0 {
				return fmt.Errorf("sql migrate database %s: %w; remaining databases not executed: %s",
					name, err, strings.Join(remaining, ", "))
			}
			return fmt.Errorf("sql migrate database %s: %w", name, err)
		}
	}
	return nil
}

// runSQLMigrationCommand migration:run 命令入口：
// 支持子命令参数筛选数据源；未注册任何迁移时返回错误，避免部署脚本误判成功。
func runSQLMigrationCommand(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	selected, err := selectSQLMigrationNames(migrationCommandFilterArgs())
	if err != nil {
		return err
	}
	if len(selected) == 0 {
		return errors.New("no sql migrations registered; call AddSQLMigrations or configure migrationDir")
	}
	return runSQLMigrationsForNames(ctx, selected)
}

func runSQLMigrationDatabase(ctx context.Context, target *sqlMigrationTarget) error {
	sqlDB, dialector, err := target.openDB()
	if err != nil {
		return err
	}
	dialect, err := gooseDialect(dialector.Name())
	if err != nil {
		return err
	}
	sqlDB, cleanup, err := target.lockPoolIfNeeded(sqlDB, dialector, dialect)
	if err != nil {
		return err
	}
	defer cleanup()
	store, err := newChecksumStore(target, dialect)
	if err != nil {
		return err
	}
	store.remaining = target.steps()
	store.needsLock = target.opts.lock && (dialect == goose.DialectMySQL || dialect == goose.DialectPostgres)
	if !store.needsLock && (target.change.command == "run" || target.change.command == "" || target.change.command == "up-to") {
		store.skipFirstList = true
	}
	provider, err := newSQLMigrationProvider(target, sqlDB, dialect, store)
	if err != nil {
		return err
	}
	// verifiedFS 校验打开的文件内容。消失的文件不会被 Goose 打开，需另行核对清单。
	sources := provider.ListSources()
	if len(sources) != len(target.files) {
		return errors.New("migration file list changed after preflight")
	}
	for i, source := range sources {
		if source.Version != target.files[i].version || source.Path != target.files[i].name {
			return fmt.Errorf("migration file list changed after preflight at %s", source.Path)
		}
	}
	// MySQL/Postgres 开启迁移锁时，ensure 延迟到锁包装器取得锁后执行，避免并发建表冲突。
	if !store.needsLock && target.change.command != "baseline" {
		if err = store.ensure(ctx, sqlDB); err != nil {
			return err
		}
	}
	xlog.Jupiter().Info("sql migrate start", append(target.logFields(), zap.String("batch_id", target.batchID))...)
	results, err := target.applyChange(ctx, sqlDB, provider, store)
	if err != nil {
		return store.recordFailure(ctx, sqlDB, err)
	}
	if target.change.command == "baseline" {
		xlog.Jupiter().Info("sql baseline recorded", append(target.logFields(), zap.Int64("version", target.change.version))...)
		return nil
	}
	if len(results) == 0 {
		xlog.Jupiter().Info("no pending sql migrations", target.logFields()...)
		return nil
	}
	for _, result := range results {
		fields := append(target.logFields(), zap.String("migration", result.String()))
		xlog.Jupiter().Info("sql migration applied", fields...)
	}
	fields := append(target.logFields(), zap.Int("count", len(results)))
	xlog.Jupiter().Info("sql migrate done", fields...)
	return nil
}

// SQLMigrationStatusAll 查询指定（或所有）已注册数据库的 SQL 迁移状态。
// names 为空时查询全部已注册数据源；单个数据源查询失败不会阻塞其他数据源展示，
// 失败信息写入对应结果的 Error 字段，同时返回汇总 error。
func SQLMigrationStatusAll(ctx context.Context, names ...string) ([]SQLMigrationStatusResult, error) {
	selected, err := selectSQLMigrationNames(names)
	if err != nil {
		return nil, err
	}

	results := make([]SQLMigrationStatusResult, 0, len(selected))
	var failures []string
	for _, name := range selected {
		if err := ctx.Err(); err != nil {
			return results, err
		}

		result := SQLMigrationStatusResult{Name: name}
		target, resolveErr := resolveSQLMigration(name)
		if target != nil {
			result.Dialect = target.dialectLabel()
			result.Dir = target.dirLabel()
		} else {
			result.Dialect = "unknown"
			result.Dir = "-"
		}

		if resolveErr == nil {
			result.Migrations, resolveErr = readSQLMigrationStatus(ctx, target)
			if target.dirty != nil {
				result.Dirty = target.dirty.err().Error()
			}
		}

		if resolveErr != nil {
			result.Error = resolveErr.Error()
			failures = append(failures, fmt.Sprintf("%s: %v", name, resolveErr))
		}
		results = append(results, result)
	}

	if len(failures) > 0 {
		return results, fmt.Errorf("query sql migrations failed: %s", strings.Join(failures, "; "))
	}
	return results, nil
}

func readSQLMigrationStatus(ctx context.Context, target *sqlMigrationTarget) ([]SQLMigrationStatus, error) {
	sqlDB, dialector, err := target.openDB()
	if err != nil {
		return nil, err
	}
	dialect, err := gooseDialect(dialector.Name())
	if err != nil {
		return nil, err
	}
	// 先校验表名等配置，再构建 Goose provider，避免非法表名提前传入 Goose。
	store, err := newChecksumStore(target, dialect)
	if err != nil {
		return nil, err
	}
	provider, err := newSQLMigrationProvider(target, sqlDB, dialect, nil)
	if err != nil {
		return nil, err
	}
	// Provider.Status 会在首次访问时建表。只读取文件列表与已有的版本历史。
	sources := provider.ListSources()
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	target.dirty, err = store.readDirty(ctx, conn)
	if err != nil {
		return nil, err
	}
	statuses := make([]SQLMigrationStatus, 0, len(sources))
	hasHistoryTable := true
	for _, source := range sources {
		status := SQLMigrationStatus{Version: source.Version, File: filepath.Base(source.Path)}
		if hasHistoryTable {
			record, err := store.GetMigration(ctx, conn, source.Version)
			switch {
			case err == nil:
				status.Applied = true
				status.AppliedAt = record.Timestamp
			case errors.Is(err, database.ErrVersionNotFound):
			case isMissingMigrationTable(dialect, err):
				hasHistoryTable = false
			default:
				return nil, err
			}
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

func isMissingMigrationTable(dialect goose.Dialect, err error) bool {
	switch dialect {
	case goose.DialectMySQL:
		return errors.Is(err, &mysqldriver.MySQLError{Number: 1146}) // ER_NO_SUCH_TABLE
	case goose.DialectPostgres:
		var pgErr interface{ SQLState() string }
		return errors.As(err, &pgErr) && pgErr.SQLState() == "42P01" // undefined_table
	case goose.DialectSQLite3:
		// SQLite 将缺表和其他 SQL 编译错误都归为 SQLITE_ERROR (1)。
		var sqliteErr interface {
			error
			Code() int
		}
		return errors.As(err, &sqliteErr) && sqliteErr.Code() == 1 && strings.Contains(sqliteErr.Error(), "no such table:")
	default:
		return false
	}
}

// PrintSQLMigrationStatus 打印指定（或所有）数据库的 SQL 迁移状态，供 migration:status 命令使用。
func PrintSQLMigrationStatus(ctx context.Context, names ...string) error {
	return WriteSQLMigrationStatus(ctx, os.Stdout, names...)
}

// WriteSQLMigrationStatus 将迁移状态写入 w，便于测试或输出重定向。
// 单个数据源查询失败时仍会输出其他数据源结果，并在最后返回汇总错误。
func WriteSQLMigrationStatus(ctx context.Context, w io.Writer, names ...string) error {
	if w == nil {
		w = os.Stdout
	}
	results, queryErr := SQLMigrationStatusAll(ctx, names...)
	if queryErr != nil && len(results) == 0 {
		return queryErr
	}
	if len(results) == 0 {
		if _, err := fmt.Fprintln(w, "no sql migrations registered"); err != nil {
			return err
		}
		return nil
	}

	for _, result := range results {
		header := fmt.Sprintf("database %s (dialect=%s, dir=%s)", result.Name, result.Dialect, result.Dir)
		if result.Error != "" {
			if _, err := fmt.Fprintf(w, "%s: error: %s\n", header, result.Error); err != nil {
				return err
			}
			continue
		}
		if result.Dirty != "" {
			if _, err := fmt.Fprintf(w, "[%s] %s\n", result.Name, result.Dirty); err != nil {
				return err
			}
		}
		applied := 0
		for _, item := range result.Migrations {
			if item.Applied {
				applied++
			}
		}
		if _, err := fmt.Fprintf(w, "%s: %d applied, %d pending\n",
			header, applied, len(result.Migrations)-applied); err != nil {
			return err
		}
		for _, item := range result.Migrations {
			state := "pending"
			if item.Applied {
				state = "applied"
			}
			var err error
			if item.Applied && !item.AppliedAt.IsZero() {
				_, err = fmt.Fprintf(w, "  [%s] %d %s (%s)\n",
					state, item.Version, item.File, item.AppliedAt.Format(time.RFC3339))
			} else {
				_, err = fmt.Fprintf(w, "  [%s] %d %s\n", state, item.Version, item.File)
			}
			if err != nil {
				return err
			}
		}
	}
	return queryErr
}

func (target *sqlMigrationTarget) openDB() (*sql.DB, gorm.Dialector, error) {
	if target.config == nil {
		if target.configErr != nil {
			return nil, nil, target.configErr
		}
		return nil, nil, fmt.Errorf("database config %s not found", target.name)
	}
	db, err := target.config.singletonWithError()
	if err != nil {
		return nil, nil, err
	}
	if db == nil {
		return nil, nil, fmt.Errorf("database %s not available", target.name)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, nil, fmt.Errorf("get sql.DB of database %s: %w", target.name, err)
	}
	return sqlDB, db.Dialector, nil
}

func (target *sqlMigrationTarget) lockPoolIfNeeded(sqlDB *sql.DB, dialector gorm.Dialector, dialect goose.Dialect) (*sql.DB, func(), error) {
	if dialect == goose.DialectMySQL && target.opts.lock && sqlDB.Stats().MaxOpenConnections == 1 {
		pool, err := openMySQLLockPool(dialector, target.config)
		if err != nil {
			return nil, nil, err
		}
		return pool, func() { _ = pool.Close() }, nil
	}
	return sqlDB, func() {}, nil
}

func openMySQLLockPool(dialector gorm.Dialector, config *Config) (*sql.DB, error) {
	mysql, ok := dialector.(*gormmysql.Dialector)
	if !ok || mysql == nil || mysql.Config == nil || mysql.Conn != nil || mysql.DSN == "" || mysql.DriverName == "" {
		return nil, errors.New("mysql table locking with maxOpenConns=1 requires a connection pool that can be reopened from its DSN")
	}
	// 使用现有连接池的 DSN，即使配置已热更新，也对同一个数据库加锁并执行迁移。
	pool, err := sql.Open(mysql.DriverName, mysql.DSN)
	if err != nil {
		return nil, fmt.Errorf("open mysql migration pool: %w", err)
	}
	// goose 持有一条迁移连接，同时从连接池获取另一条连接用于表锁和续约。
	pool.SetMaxOpenConns(2)
	pool.SetMaxIdleConns(2)
	if config != nil {
		if config.ConnMaxLifetime > 0 {
			pool.SetConnMaxLifetime(config.ConnMaxLifetime)
		}
		if config.ConnMaxIdleTime > 0 {
			pool.SetConnMaxIdleTime(config.ConnMaxIdleTime)
		}
	}
	return pool, nil
}

func newSQLMigrationProvider(target *sqlMigrationTarget, sqlDB *sql.DB, dialect goose.Dialect, store *checksumStore) (*goose.Provider, error) {
	opts := []goose.ProviderOption{
		goose.WithDisableGlobalRegistry(true),
		goose.WithVerbose(target.opts.verbose),
		goose.WithLogger(gooseZapLogger{fields: target.logFields()}),
	}
	if store == nil && target.opts.tableName != "" {
		opts = append(opts, goose.WithTableName(target.opts.tableName))
	}
	if target.opts.allowOutOfOrder {
		opts = append(opts, goose.WithAllowOutofOrder(true))
	}
	if store != nil && target.opts.lock {
		switch dialect {
		case goose.DialectMySQL:
			locker, err := lock.NewMySQLTableLocker(target.opts.mysqlLockerOptions...)
			if err != nil {
				return nil, fmt.Errorf("create mysql migration locker: %w", err)
			}
			opts = append(opts, goose.WithLocker(&migrationTableLocker{inner: locker, store: store}))
		case goose.DialectPostgres:
			locker, err := lock.NewPostgresSessionLocker(target.opts.postgresSessionLockerOptions...)
			if err != nil {
				return nil, fmt.Errorf("create postgres migration locker: %w", err)
			}
			opts = append(opts, goose.WithSessionLocker(&migrationSessionLocker{inner: locker, store: store}))
		}
	}
	if store != nil {
		opts = append(opts, goose.WithStore(store))
		dialect = goose.DialectCustom
	}
	return goose.NewProvider(dialect, sqlDB, target.fsys, opts...)
}

// migrationUnlockTimeout 限制断开或取消后释放迁移锁的等待时间，避免永久阻塞。
const migrationUnlockTimeout = 5 * time.Second

// migrationTableLocker 包装 MySQL 表锁：持锁后标记 lockHeld 并初始化元数据保护表，解锁时附加超时保护。
type migrationTableLocker struct {
	inner lock.Locker
	store *checksumStore
}

func (l *migrationTableLocker) Lock(ctx context.Context, db *sql.DB) error {
	if err := l.inner.Lock(ctx, db); err != nil {
		return err
	}
	l.store.lockHeld = true
	if err := l.store.ensure(ctx, db); err != nil {
		l.store.lockHeld = false
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migrationUnlockTimeout)
		defer cancel()
		return errors.Join(err, l.inner.Unlock(unlockCtx, db))
	}
	return nil
}

func (l *migrationTableLocker) Unlock(ctx context.Context, db *sql.DB) error {
	defer func() { l.store.lockHeld = false }()
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migrationUnlockTimeout)
	defer cancel()
	return l.inner.Unlock(unlockCtx, db)
}

// migrationSessionLocker 包装 PostgreSQL 会话锁：持锁后标记 lockHeld 并初始化元数据保护表，解锁时附加超时保护。
type migrationSessionLocker struct {
	inner lock.SessionLocker
	store *checksumStore
}

func (l *migrationSessionLocker) SessionLock(ctx context.Context, conn *sql.Conn) error {
	if err := l.inner.SessionLock(ctx, conn); err != nil {
		return err
	}
	l.store.lockHeld = true
	if err := l.store.ensure(ctx, conn); err != nil {
		l.store.lockHeld = false
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migrationUnlockTimeout)
		defer cancel()
		return errors.Join(err, l.inner.SessionUnlock(unlockCtx, conn))
	}
	return nil
}

func (l *migrationSessionLocker) SessionUnlock(ctx context.Context, conn *sql.Conn) error {
	defer func() { l.store.lockHeld = false }()
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migrationUnlockTimeout)
	defer cancel()
	return l.inner.SessionUnlock(unlockCtx, conn)
}

func gooseDialect(driverName string) (goose.Dialect, error) {
	switch driverName {
	case "mysql":
		return goose.DialectMySQL, nil
	case "postgres":
		return goose.DialectPostgres, nil
	case "sqlite":
		return goose.DialectSQLite3, nil
	default:
		return "", fmt.Errorf("unsupported database dialect for sql migrations: %s", driverName)
	}
}

// gooseZapLogger 将 goose 日志接入 jupiter xlog，并附带数据源标识
type gooseZapLogger struct {
	fields []zap.Field
}

func (l gooseZapLogger) logFields() []zap.Field {
	fields := make([]zap.Field, 0, len(l.fields)+1)
	fields = append(fields, l.fields...)
	fields = append(fields, zap.String("component", "goose"))
	return fields
}

func (l gooseZapLogger) Printf(format string, v ...any) {
	xlog.Jupiter().Info(fmt.Sprintf(format, v...), l.logFields()...)
}

func (l gooseZapLogger) Fatalf(format string, v ...any) {
	xlog.Jupiter().Error(fmt.Sprintf(format, v...), l.logFields()...)
}

func init() {
	for _, action := range []string{"lint", "rollback-plan", "repair", "rollback", "up-to", "down-to", "baseline", "version", "history"} {
		worker.RegisterCLI("migration:"+action, func(ctx context.Context) error {
			return runMigrationAction(ctx, os.Stdout, action, migrationCommandFilterArgs())
		})
	}
	worker.RegisterCLI("migration:run", runSQLMigrationCommand)
	worker.RegisterCLI("migration:create", func(ctx context.Context) error {
		args := migrationCommandFilterArgs()
		if len(args) != 2 {
			return errors.New("usage: migration:create <description> <database>")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		path, err := CreateSQLMigration(args[1], args[0])
		if err == nil {
			fmt.Println(path)
		}
		return err
	})
	worker.RegisterCLI("migration:validate", func(ctx context.Context) error {
		if err := ValidateSQLMigrations(ctx, migrationCommandFilterArgs()...); err != nil {
			return err
		}
		fmt.Println("SQL migration files valid")
		return nil
	})
	worker.RegisterCLI("migration:plan", func(ctx context.Context) error {
		return WriteSQLMigrationPlan(ctx, os.Stdout, migrationCommandFilterArgs()...)
	})
	worker.RegisterCLI("migration:status", func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return PrintSQLMigrationStatus(ctx, migrationCommandFilterArgs()...)
	})
}
