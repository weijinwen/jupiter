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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
	"github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/flag"
	"github.com/weijinwen/jupiter/pkg/worker"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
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
	// Error 查询该数据源失败时的错误信息，成功时为空
	Error string
}

func (config *Config) applySQLMigrationConfig(opts *sqlMigrationOptions) {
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
	for name, item := range databases {
		values, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if dir, _ := values["migrationDir"].(string); dir != "" {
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
	case "migration:run", "migration:status":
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
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := runSQLMigrationDatabase(ctx, name); err != nil {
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

func runSQLMigrationDatabase(ctx context.Context, name string) error {
	target, err := resolveSQLMigration(name)
	if err != nil {
		return err
	}
	provider, err := newSQLMigrationProvider(target, true)
	if err != nil {
		return err
	}
	xlog.Jupiter().Info("sql migrate start", target.logFields()...)
	results, err := provider.Up(ctx)
	if err != nil {
		return err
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
			provider, providerErr := newSQLMigrationProvider(target, false)
			if providerErr != nil {
				resolveErr = providerErr
			} else {
				statuses, statusErr := provider.Status(ctx)
				if statusErr != nil {
					resolveErr = statusErr
				} else {
					status := make([]SQLMigrationStatus, 0, len(statuses))
					for _, item := range statuses {
						if item == nil || item.Source == nil {
							continue
						}
						status = append(status, SQLMigrationStatus{
							Version:   item.Source.Version,
							File:      filepath.Base(item.Source.Path),
							Applied:   item.State == goose.StateApplied,
							AppliedAt: item.AppliedAt,
						})
					}
					result.Migrations = status
				}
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

func newSQLMigrationProvider(target *sqlMigrationTarget, withLock bool) (*goose.Provider, error) {
	if target == nil {
		return nil, errors.New("sql migration target is nil")
	}
	if target.config == nil {
		if target.configErr != nil {
			return nil, target.configErr
		}
		return nil, fmt.Errorf("database config %s not found", target.name)
	}
	db, err := target.config.singletonWithError()
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, fmt.Errorf("database %s not available", target.name)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("get sql.DB of database %s: %w", target.name, err)
	}
	dialect, err := gooseDialect(db.Dialector.Name())
	if err != nil {
		return nil, err
	}

	opts := []goose.ProviderOption{
		goose.WithVerbose(target.opts.verbose),
		goose.WithLogger(gooseZapLogger{fields: target.logFields()}),
	}
	if target.opts.tableName != "" {
		opts = append(opts, goose.WithTableName(target.opts.tableName))
	}
	if target.opts.allowOutOfOrder {
		opts = append(opts, goose.WithAllowOutofOrder(true))
	}
	if withLock && target.opts.lock {
		switch dialect {
		case goose.DialectMySQL:
			locker, err := lock.NewMySQLTableLocker(target.opts.mysqlLockerOptions...)
			if err != nil {
				return nil, fmt.Errorf("create mysql migration locker: %w", err)
			}
			opts = append(opts, goose.WithLocker(locker))
		case goose.DialectPostgres:
			locker, err := lock.NewPostgresSessionLocker(target.opts.postgresSessionLockerOptions...)
			if err != nil {
				return nil, fmt.Errorf("create postgres migration locker: %w", err)
			}
			opts = append(opts, goose.WithSessionLocker(locker))
		}
	}
	return goose.NewProvider(dialect, sqlDB, target.fsys, opts...)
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
	worker.RegisterFunc("migration:run", runSQLMigrationCommand)
	worker.RegisterFunc("migration:status", func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return PrintSQLMigrationStatus(ctx, migrationCommandFilterArgs()...)
	})
}
