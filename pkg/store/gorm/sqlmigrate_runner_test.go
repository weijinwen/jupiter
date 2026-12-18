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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	cfg "github.com/weijinwen/jupiter/pkg/conf"
)

// resetSQLMigrationRegistry 清空全局 SQL 迁移注册表，并在测试结束后恢复。
func resetSQLMigrationRegistry(t *testing.T) {
	t.Helper()
	sqlMigrations.mu.Lock()
	old := sqlMigrations.items
	sqlMigrations.items = make(map[string]fs.FS)
	sqlMigrations.mu.Unlock()
	t.Cleanup(func() {
		sqlMigrations.mu.Lock()
		sqlMigrations.items = old
		sqlMigrations.mu.Unlock()
	})
}

// loadMigrationTestConfig 为指定数据库名加载最小配置，测试结束后重置配置。
func loadMigrationTestConfig(t *testing.T, name, dsn string) {
	t.Helper()
	content := fmt.Sprintf("[jupiter.database.%s]\ndsn = %q\nretry = 0\n", name, dsn)
	require.NoError(t, cfg.LoadFromReader(strings.NewReader(content), toml.Unmarshal))
	t.Cleanup(cfg.Reset)
}

func writeSQLMigration(t *testing.T, dir, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
}

// TestSQLMigrationRunnerWithSQLite 验证 SQL 文件迁移流程：
// 多语句文件执行、重复执行跳过、状态查询与版本记录表创建。
func TestSQLMigrationRunnerWithSQLite(t *testing.T) {
	resetSQLMigrationRegistry(t)

	dir := t.TempDir()
	dsn := "file:" + filepath.Join(dir, "sqlmigrate.db") + "?_pragma=busy_timeout(5000)"
	loadMigrationTestConfig(t, "sql-migrate-runner", dsn)

	db := StdConfig("sql-migrate-runner").MustSingleton()
	require.NotNil(t, db)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	migrationDir := filepath.Join(dir, "database")
	require.NoError(t, os.MkdirAll(migrationDir, 0o700))
	writeSQLMigration(t, migrationDir, "202612170001_init.sql", `-- +goose Up
CREATE TABLE sql_users (id INTEGER PRIMARY KEY, name TEXT);
CREATE TABLE sql_posts (id INTEGER PRIMARY KEY, title TEXT);
`)
	writeSQLMigration(t, migrationDir, "202612180001_seed.sql", `-- +goose Up
INSERT INTO sql_posts (id, title) VALUES (1, 'hello');
`)
	AddSQLMigrations("sql-migrate-runner", os.DirFS(migrationDir))

	ctx := context.Background()
	status, err := SQLMigrationStatusAll(ctx)
	require.NoError(t, err)
	require.Len(t, status, 1)
	assert.Equal(t, "sql-migrate-runner", status[0].Name)
	require.Len(t, status[0].Migrations, 2)
	assert.Equal(t, int64(202612170001), status[0].Migrations[0].Version)
	assert.Equal(t, "202612170001_init.sql", status[0].Migrations[0].File)
	assert.False(t, status[0].Migrations[0].Applied)
	assert.False(t, status[0].Migrations[1].Applied)

	require.NoError(t, RunSQLMigrations(ctx))
	assert.True(t, db.Migrator().HasTable("sql_users"))
	assert.True(t, db.Migrator().HasTable("sql_posts"))
	assert.True(t, db.Migrator().HasTable("goose_db_version"))

	var count int64
	require.NoError(t, db.Table("sql_posts").Count(&count).Error)
	assert.EqualValues(t, 1, count)

	// 再次执行应跳过已执行的文件，不重复插入数据
	require.NoError(t, RunSQLMigrations(ctx))
	require.NoError(t, db.Table("sql_posts").Count(&count).Error)
	assert.EqualValues(t, 1, count)

	status, err = SQLMigrationStatusAll(ctx)
	require.NoError(t, err)
	require.Len(t, status, 1)
	require.Len(t, status[0].Migrations, 2)
	assert.True(t, status[0].Migrations[0].Applied)
	assert.True(t, status[0].Migrations[1].Applied)
	require.NoError(t, PrintSQLMigrationStatus(ctx))
}

// TestRunSQLMigrationsNoRegistered 验证没有注册 SQL 迁移时直接返回成功。
func TestRunSQLMigrationsNoRegistered(t *testing.T) {
	resetSQLMigrationRegistry(t)
	require.NoError(t, RunSQLMigrations(context.Background()))
	results, err := SQLMigrationStatusAll(context.Background())
	require.NoError(t, err)
	assert.Empty(t, results)
}
