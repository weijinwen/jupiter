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
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/go-gormigrate/gormigrate/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	cfg "github.com/weijinwen/jupiter/pkg/conf"
	"gorm.io/gorm"
)

type runnerUser struct {
	ID   uint `gorm:"primaryKey"`
	Name string
}

// resetMigrationRegistry 清空全局迁移注册表，并在测试结束后恢复。
func resetMigrationRegistry(t *testing.T) {
	t.Helper()
	migrations.mu.Lock()
	old := migrations.items
	migrations.items = make(map[string][]*gormigrate.Migration)
	migrations.mu.Unlock()
	t.Cleanup(func() {
		migrations.mu.Lock()
		migrations.items = old
		migrations.mu.Unlock()
	})
}

// loadMigrationTestConfig 为指定数据库名加载最小配置，测试结束后重置配置。
func loadMigrationTestConfig(t *testing.T, name, dsn string) {
	t.Helper()
	content := fmt.Sprintf("[jupiter.database.%s]\ndsn = %q\nretry = 0\n", name, dsn)
	require.NoError(t, cfg.LoadFromReader(strings.NewReader(content), toml.Unmarshal))
	t.Cleanup(cfg.Reset)
}

// TestMigrateRunnerWithSQLite 验证 AddMigration/Migrate/MigrationStatusAll 的完整流程：
// 首次执行未迁移项、重复执行跳过已迁移项、状态正确。
func TestMigrateRunnerWithSQLite(t *testing.T) {
	resetMigrationRegistry(t)

	dir := t.TempDir()
	dsn := "file:" + filepath.Join(dir, "runner.db") + "?_pragma=busy_timeout(5000)"
	loadMigrationTestConfig(t, "migrate-runner", dsn)

	db := StdConfig("migrate-runner").MustSingleton()
	require.NotNil(t, db)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	var migrated []string
	AddMigrations("migrate-runner",
		&gormigrate.Migration{
			ID: "2026121701",
			Migrate: func(tx *gorm.DB) error {
				migrated = append(migrated, "2026121701")
				return tx.Table("runner_users").AutoMigrate(&runnerUser{})
			},
			Rollback: func(tx *gorm.DB) error {
				return tx.Table("runner_users").Migrator().DropTable(&runnerUser{})
			},
		},
		&gormigrate.Migration{
			ID: "2026121702",
			Migrate: func(tx *gorm.DB) error {
				migrated = append(migrated, "2026121702")
				return tx.Table("runner_posts").AutoMigrate(&runnerUser{})
			},
		},
	)

	require.NoError(t, Migrate(context.Background()))
	assert.Equal(t, []string{"2026121701", "2026121702"}, migrated)
	assert.True(t, db.Migrator().HasTable("runner_users"))
	assert.True(t, db.Migrator().HasTable("runner_posts"))
	assert.True(t, db.Migrator().HasTable(MigrationTableName))

	// 再次执行不应重复迁移
	migrated = nil
	require.NoError(t, Migrate(context.Background()))
	assert.Empty(t, migrated)

	status, err := MigrationStatusAll()
	require.NoError(t, err)
	require.Len(t, status, 1)
	assert.Equal(t, "migrate-runner", status[0].Name)
	require.Len(t, status[0].Migrations, 2)
	assert.True(t, status[0].Migrations[0].Applied)
	assert.True(t, status[0].Migrations[1].Applied)
}

// TestMigrationStatusBeforeMigrate 验证未执行时状态为 pending。
func TestMigrationStatusBeforeMigrate(t *testing.T) {
	resetMigrationRegistry(t)

	dir := t.TempDir()
	dsn := "file:" + filepath.Join(dir, "status.db") + "?_pragma=busy_timeout(5000)"
	loadMigrationTestConfig(t, "migrate-status", dsn)

	db := StdConfig("migrate-status").MustSingleton()
	require.NotNil(t, db)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	AddMigration("migrate-status", &gormigrate.Migration{
		ID: "2026121703",
		Migrate: func(tx *gorm.DB) error {
			return tx.Table("status_users").AutoMigrate(&runnerUser{})
		},
	})

	status, err := MigrationStatusAll()
	require.NoError(t, err)
	require.Len(t, status, 1)
	require.Len(t, status[0].Migrations, 1)
	assert.False(t, status[0].Migrations[0].Applied)
	assert.False(t, db.Migrator().HasTable(MigrationTableName))

	require.NoError(t, Migrate(context.Background()))
	status, err = MigrationStatusAll()
	require.NoError(t, err)
	assert.True(t, status[0].Migrations[0].Applied)
}

// TestMigrateNoRegistered 验证没有注册迁移时直接返回成功。
func TestMigrateNoRegistered(t *testing.T) {
	resetMigrationRegistry(t)
	require.NoError(t, Migrate(context.Background()))
	results, err := MigrationStatusAll()
	require.NoError(t, err)
	assert.Empty(t, results)
}
