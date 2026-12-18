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
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"sync"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
	"github.com/weijinwen/jupiter/pkg/worker"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
)

// sqlMigrationRegistry 按数据库配置名维护 SQL 迁移文件系统
type sqlMigrationRegistry struct {
	mu    sync.RWMutex
	items map[string]fs.FS
}

var sqlMigrations = &sqlMigrationRegistry{}

func (r *sqlMigrationRegistry) register(name string, fsys fs.FS) {
	if name == "" || fsys == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.items == nil {
		r.items = make(map[string]fs.FS)
	}
	r.items[name] = fsys
}

func (r *sqlMigrationRegistry) get(name string) fs.FS {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.items[name]
}

func (r *sqlMigrationRegistry) names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.items))
	for name := range r.items {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (r *sqlMigrationRegistry) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = make(map[string]fs.FS)
}

// AddSQLMigrations 为指定数据库注册 SQL 迁移文件系统。
// name 对应 gorm.StdConfig(name) 中的配置名（如 "mysql" 对应 [jupiter.database.mysql]）。
// fsys 通常使用 os.DirFS("database") 或 embed.FS 的子目录。
// 迁移文件需按 goose 规范命名：<版本号>_<描述>.sql，如 202612170001_init.sql。
func AddSQLMigrations(name string, fsys fs.FS) {
	sqlMigrations.register(name, fsys)
}

// SQLMigrationStatus 单条 SQL 迁移的状态
type SQLMigrationStatus struct {
	// Version 迁移版本号
	Version int64
	// File 迁移文件名
	File string
	// Applied 是否已执行
	Applied bool
}

// SQLMigrationStatusResult 单个数据库的 SQL 迁移状态
type SQLMigrationStatusResult struct {
	// Name 数据库配置名
	Name string
	// Migrations 按版本号升序排列的迁移状态
	Migrations []SQLMigrationStatus
}

// RunSQLMigrations 执行所有已注册数据库尚未执行的 SQL 迁移文件。
// 已执行过的版本由 goose（记录表 goose_db_version）自动跳过。
func RunSQLMigrations(ctx context.Context) error {
	names := sqlMigrations.names()
	if len(names) == 0 {
		xlog.Jupiter().Info("no sql migrations registered, skip")
		return nil
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := runSQLMigrationDatabase(ctx, name); err != nil {
			return fmt.Errorf("sql migrate database %s: %w", name, err)
		}
	}
	return nil
}

func runSQLMigrationDatabase(ctx context.Context, name string) error {
	provider, err := newSQLMigrationProvider(name, true)
	if err != nil {
		return err
	}
	xlog.Jupiter().Info("sql migrate start", zap.String("database", name))
	results, err := provider.Up(ctx)
	if err != nil {
		return err
	}
	if len(results) == 0 {
		xlog.Jupiter().Info("no pending sql migrations", zap.String("database", name))
		return nil
	}
	for _, result := range results {
		xlog.Jupiter().Info("sql migration applied",
			zap.String("database", name),
			zap.String("migration", result.String()),
		)
	}
	xlog.Jupiter().Info("sql migrate done", zap.String("database", name), zap.Int("count", len(results)))
	return nil
}

// SQLMigrationStatusAll 查询所有已注册数据库的 SQL 迁移状态。
func SQLMigrationStatusAll(ctx context.Context) ([]SQLMigrationStatusResult, error) {
	names := sqlMigrations.names()
	results := make([]SQLMigrationStatusResult, 0, len(names))
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		provider, err := newSQLMigrationProvider(name, false)
		if err != nil {
			return nil, fmt.Errorf("query sql migrations of database %s: %w", name, err)
		}
		statuses, err := provider.Status(ctx)
		if err != nil {
			return nil, fmt.Errorf("query sql migrations of database %s: %w", name, err)
		}
		status := make([]SQLMigrationStatus, 0, len(statuses))
		for _, item := range statuses {
			if item == nil || item.Source == nil {
				continue
			}
			status = append(status, SQLMigrationStatus{
				Version: item.Source.Version,
				File:    filepath.Base(item.Source.Path),
				Applied: item.State == goose.StateApplied,
			})
		}
		results = append(results, SQLMigrationStatusResult{Name: name, Migrations: status})
	}
	return results, nil
}

// PrintSQLMigrationStatus 打印所有已注册数据库的 SQL 迁移状态，供 migration:status 命令使用。
func PrintSQLMigrationStatus(ctx context.Context) error {
	results, err := SQLMigrationStatusAll(ctx)
	if err != nil {
		return err
	}
	if len(results) == 0 {
		fmt.Println("no sql migrations registered")
		return nil
	}
	for _, result := range results {
		fmt.Printf("database %s:\n", result.Name)
		for _, item := range result.Migrations {
			state := "pending"
			if item.Applied {
				state = "applied"
			}
			fmt.Printf("  [%s] %s\n", state, item.File)
		}
	}
	return nil
}

func newSQLMigrationProvider(name string, withLock bool) (*goose.Provider, error) {
	fsys := sqlMigrations.get(name)
	if fsys == nil {
		return nil, fmt.Errorf("no sql migrations registered for database %s", name)
	}
	db := StdConfig(name).MustSingleton()
	if db == nil {
		return nil, fmt.Errorf("database %s not available", name)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("get sql.DB of database %s: %w", name, err)
	}
	dialect, err := gooseDialect(db.Dialector.Name())
	if err != nil {
		return nil, err
	}
	opts := []goose.ProviderOption{goose.WithVerbose(true)}
	if withLock && dialect == goose.DialectMySQL {
		locker, err := lock.NewMySQLTableLocker()
		if err != nil {
			return nil, fmt.Errorf("create mysql migration locker: %w", err)
		}
		opts = append(opts, goose.WithLocker(locker))
	}
	return goose.NewProvider(dialect, sqlDB, fsys, opts...)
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

func init() {
	worker.RegisterFunc("migration:run", RunSQLMigrations)
	worker.RegisterFunc("migration:status", func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return PrintSQLMigrationStatus(ctx)
	})
}
