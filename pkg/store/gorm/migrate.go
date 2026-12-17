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
	"sort"
	"sync"

	"github.com/go-gormigrate/gormigrate/v2"
	"github.com/weijinwen/jupiter/pkg/worker"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	// MigrationTableName 迁移记录表默认表名
	MigrationTableName = "migrations"
	// MigrationIDColumnName 迁移记录表 ID 列名
	MigrationIDColumnName = "id"
)

// migrationRegistry 按数据库配置名维护迁移列表，保持注册顺序
type migrationRegistry struct {
	mu    sync.RWMutex
	items map[string][]*gormigrate.Migration
}

var migrations = &migrationRegistry{}

func (r *migrationRegistry) register(name string, ms ...*gormigrate.Migration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.items == nil {
		r.items = make(map[string][]*gormigrate.Migration)
	}
	for _, m := range ms {
		if m == nil {
			continue
		}
		r.items[name] = append(r.items[name], m)
	}
}

func (r *migrationRegistry) get(name string) []*gormigrate.Migration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	list := r.items[name]
	out := make([]*gormigrate.Migration, len(list))
	copy(out, list)
	return out
}

func (r *migrationRegistry) names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.items))
	for name, list := range r.items {
		if len(list) > 0 {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func (r *migrationRegistry) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = make(map[string][]*gormigrate.Migration)
}

// AddMigration 为指定数据库配置名注册一条迁移，按注册顺序执行。
// name 对应 gorm.StdConfig(name) 中的配置名（如 "mysql" 对应 [jupiter.database.mysql]）。
func AddMigration(name string, m *gormigrate.Migration) {
	migrations.register(name, m)
}

// AddMigrations 为指定数据库配置名批量注册迁移。
func AddMigrations(name string, ms ...*gormigrate.Migration) {
	migrations.register(name, ms...)
}

// MigrationStatus 单条迁移的状态
type MigrationStatus struct {
	// ID 迁移标识
	ID string
	// Applied 是否已执行
	Applied bool
}

// MigrationStatusResult 单个数据库的迁移状态
type MigrationStatusResult struct {
	// Name 数据库配置名
	Name string
	// Migrations 按注册顺序排列的迁移状态
	Migrations []MigrationStatus
}

// Migrate 执行所有已注册数据库中尚未执行的迁移，已执行过的迁移会自动跳过。
func Migrate(ctx context.Context) error {
	names := migrations.names()
	if len(names) == 0 {
		xlog.Jupiter().Info("no migrations registered, skip")
		return nil
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := migrateDatabase(name); err != nil {
			return fmt.Errorf("migrate database %s: %w", name, err)
		}
	}
	return nil
}

func migrateDatabase(name string) error {
	list := migrations.get(name)
	if len(list) == 0 {
		return nil
	}
	db := StdConfig(name).MustSingleton()
	if db == nil {
		return fmt.Errorf("database %s not available", name)
	}

	xlog.Jupiter().Info("migrate start", zap.String("database", name), zap.Int("count", len(list)))
	m := gormigrate.New(db, migrationOptions(), list)
	if err := m.Migrate(); err != nil {
		return err
	}
	xlog.Jupiter().Info("migrate done", zap.String("database", name))
	return nil
}

// MigrationStatusAll 查询所有已注册数据库的迁移状态。
func MigrationStatusAll() ([]MigrationStatusResult, error) {
	names := migrations.names()
	results := make([]MigrationStatusResult, 0, len(names))
	for _, name := range names {
		db := StdConfig(name).MustSingleton()
		if db == nil {
			return nil, fmt.Errorf("database %s not available", name)
		}
		status, err := migrationStatus(db, migrations.get(name))
		if err != nil {
			return nil, fmt.Errorf("query migrations of database %s: %w", name, err)
		}
		results = append(results, MigrationStatusResult{Name: name, Migrations: status})
	}
	return results, nil
}

// PrintMigrationStatus 打印所有已注册数据库的迁移状态，供 migrate:status 命令使用。
func PrintMigrationStatus() error {
	results, err := MigrationStatusAll()
	if err != nil {
		return err
	}
	if len(results) == 0 {
		fmt.Println("no migrations registered")
		return nil
	}
	for _, result := range results {
		fmt.Printf("database %s:\n", result.Name)
		for _, item := range result.Migrations {
			state := "pending"
			if item.Applied {
				state = "applied"
			}
			fmt.Printf("  [%s] %s\n", state, item.ID)
		}
	}
	return nil
}

func migrationStatus(db *gorm.DB, list []*gormigrate.Migration) ([]MigrationStatus, error) {
	applied := make(map[string]bool, len(list))
	if db.Migrator().HasTable(MigrationTableName) {
		var ids []string
		if err := db.Table(MigrationTableName).Pluck(MigrationIDColumnName, &ids).Error; err != nil {
			return nil, err
		}
		for _, id := range ids {
			applied[id] = true
		}
	}
	result := make([]MigrationStatus, 0, len(list))
	for _, m := range list {
		result = append(result, MigrationStatus{ID: m.ID, Applied: applied[m.ID]})
	}
	return result, nil
}

func migrationOptions() *gormigrate.Options {
	opts := *gormigrate.DefaultOptions
	opts.TableName = MigrationTableName
	opts.IDColumnName = MigrationIDColumnName
	return &opts
}

func init() {
	worker.RegisterFunc("migrate", Migrate)
	worker.RegisterFunc("migrate:status", func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return PrintMigrationStatus()
	})
}
