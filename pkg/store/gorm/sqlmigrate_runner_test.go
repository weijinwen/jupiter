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
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	cfg "github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/singleton"
	gormmysql "gorm.io/driver/mysql"
)

// resetSQLMigrationRegistry 清空全局 SQL 迁移注册表，并在测试结束后恢复。
func resetSQLMigrationRegistry(t *testing.T) {
	t.Helper()
	sqlMigrations.mu.Lock()
	old := sqlMigrations.items
	sqlMigrations.items = make(map[string]sqlMigrationEntry)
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
	loadMigrationTestConfigWithExtra(t, name, dsn, "")
}

// loadMigrationTestConfigWithExtra 为指定数据库名加载最小配置并追加额外配置项。
func loadMigrationTestConfigWithExtra(t *testing.T, name, dsn, extra string) {
	t.Helper()
	content := fmt.Sprintf("[jupiter.database.%s]\ndsn = %q\nretry = 0\n%s", name, dsn, extra)
	loadRawMigrationTestConfig(t, content)
}

// loadRawMigrationTestConfig 加载完整配置内容，测试结束后重置配置。
func loadRawMigrationTestConfig(t *testing.T, content string) {
	t.Helper()
	require.NoError(t, cfg.LoadFromReader(strings.NewReader(content), toml.Unmarshal))
	t.Cleanup(cfg.Reset)
	// 同一进程重复运行迁移测试时，不能复用上轮已关闭的连接池。
	databases, _ := cfg.Get(constant.ConfigKey("database")).(map[string]any)
	for name := range databases {
		key := constant.ConfigKey("database." + name)
		old, _ := singleton.Load(constant.ModuleStoreGorm, key)
		singleton.Store(constant.ModuleStoreGorm, key, nil)
		t.Cleanup(func() {
			if value, _ := singleton.Load(constant.ModuleStoreGorm, key); value != nil {
				closeTestDB(t, value.(*DB))
			}
			singleton.Store(constant.ModuleStoreGorm, key, old)
		})
	}
}

func writeSQLMigration(t *testing.T, dir, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
}

func closeTestDB(t *testing.T, db *DB) {
	t.Helper()
	if db == nil {
		return
	}
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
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
	t.Cleanup(func() { closeTestDB(t, db) })

	migrationDir := filepath.Join(dir, "database")
	require.NoError(t, os.MkdirAll(migrationDir, 0o700))
	writeSQLMigration(t, migrationDir, "202612170001_init.sql", `-- +goose Up
CREATE TABLE sql_users (id INTEGER PRIMARY KEY, name TEXT);
CREATE TABLE sql_posts (id INTEGER PRIMARY KEY, title TEXT);
`)
	writeSQLMigration(t, migrationDir, "202612180001_seed.sql", `-- +goose Up
INSERT INTO sql_posts (id, title) VALUES (1, 'hello');
`)
	require.NoError(t, AddSQLMigrations("sql-migrate-runner", os.DirFS(migrationDir)))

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
	assert.False(t, db.Migrator().HasTable(goose.DefaultTablename))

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
	assert.False(t, status[0].Migrations[0].AppliedAt.IsZero())
	assert.True(t, status[0].Migrations[1].Applied)

	var buf bytes.Buffer
	require.NoError(t, WriteSQLMigrationStatus(ctx, &buf))
	assert.Contains(t, buf.String(), "database sql-migrate-runner (dialect=sqlite, dir=-): 2 applied, 0 pending")
	assert.Contains(t, buf.String(), "202612170001_init.sql")
}

// TestRunSQLMigrationsNoRegistered 验证没有注册 SQL 迁移时：
// 库函数按无迁移处理，migration:run 命令返回错误，状态输出给出提示。
func TestRunSQLMigrationsNoRegistered(t *testing.T) {
	resetSQLMigrationRegistry(t)
	cfg.Reset()

	require.NoError(t, RunSQLMigrations(context.Background()))
	require.Error(t, runSQLMigrationCommand(context.Background()))

	results, err := SQLMigrationStatusAll(context.Background())
	require.NoError(t, err)
	assert.Empty(t, results)

	var buf bytes.Buffer
	require.NoError(t, WriteSQLMigrationStatus(context.Background(), &buf))
	assert.Contains(t, buf.String(), "no sql migrations registered")
}

// TestAddSQLMigrationsValidation 验证注册参数与重复注册的校验。
func TestAddSQLMigrationsValidation(t *testing.T) {
	resetSQLMigrationRegistry(t)

	dir := t.TempDir()
	require.Error(t, AddSQLMigrations("", os.DirFS(dir)))
	require.Error(t, AddSQLMigrations("validation-db", nil))
	require.Error(t, AddSQLMigrations("validation-db", os.DirFS(dir), WithSQLMigrationTableName("")))
	require.NoError(t, AddSQLMigrations("validation-db", os.DirFS(dir)))
	require.Error(t, AddSQLMigrations("validation-db", os.DirFS(dir)))
}

// TestSQLMigrationTableNameOption 验证通过可选参数自定义迁移记录表名并关闭日志。
func TestSQLMigrationTableNameOption(t *testing.T) {
	resetSQLMigrationRegistry(t)

	dir := t.TempDir()
	dsn := "file:" + filepath.Join(dir, "option.db") + "?_pragma=busy_timeout(5000)"
	loadMigrationTestConfig(t, "sql-migrate-option", dsn)

	db := StdConfig("sql-migrate-option").MustSingleton()
	require.NotNil(t, db)
	t.Cleanup(func() { closeTestDB(t, db) })

	migrationDir := filepath.Join(dir, "database")
	require.NoError(t, os.MkdirAll(migrationDir, 0o700))
	writeSQLMigration(t, migrationDir, "202612170001_init.sql", `-- +goose Up
CREATE TABLE opt_items (id INTEGER PRIMARY KEY);
`)
	require.NoError(t, AddSQLMigrations("sql-migrate-option", os.DirFS(migrationDir),
		WithSQLMigrationTableName("custom_goose_version"),
		WithSQLMigrationVerbose(false),
	))

	ctx := context.Background()
	require.NoError(t, RunSQLMigrations(ctx))
	assert.True(t, db.Migrator().HasTable("opt_items"))
	assert.True(t, db.Migrator().HasTable("custom_goose_version"))
	assert.False(t, db.Migrator().HasTable("goose_db_version"))
	status, err := SQLMigrationStatusAll(ctx)
	require.NoError(t, err)
	require.Len(t, status, 1)
	require.Len(t, status[0].Migrations, 1)
	assert.True(t, status[0].Migrations[0].Applied)
	assert.False(t, status[0].Migrations[0].AppliedAt.IsZero())
}

// TestSQLMigrationsFromConfig 验证无需代码注册，直接通过数据库配置项启用迁移。
func TestSQLMigrationsFromConfig(t *testing.T) {
	resetSQLMigrationRegistry(t)

	dir := t.TempDir()
	dsn := "file:" + filepath.Join(dir, "config.db") + "?_pragma=busy_timeout(5000)"
	migrationDir := filepath.Join(dir, "database")
	require.NoError(t, os.MkdirAll(migrationDir, 0o700))
	writeSQLMigration(t, migrationDir, "202612170001_init.sql", `-- +goose Up
CREATE TABLE cfg_items (id INTEGER PRIMARY KEY);
`)
	extra := fmt.Sprintf("MigrationDir = %q\nmigrationTable = %q\nmigrationLock = false\nmigrationVerbose = false\nmigrationAllowOutOfOrder = true\n",
		migrationDir, "cfg_goose_version")
	loadMigrationTestConfigWithExtra(t, "sql-migrate-config", dsn, extra)

	target, err := resolveSQLMigration("sql-migrate-config")
	require.NoError(t, err)
	require.NotNil(t, target.fsys)
	assert.Equal(t, "sqlite", target.dialect)
	assert.Equal(t, migrationDir, target.dir)
	assert.Equal(t, "cfg_goose_version", target.opts.tableName)
	assert.False(t, target.opts.lock)
	assert.False(t, target.opts.verbose)
	assert.True(t, target.opts.allowOutOfOrder)

	ctx := context.Background()
	status, err := SQLMigrationStatusAll(ctx)
	require.NoError(t, err)
	require.Len(t, status, 1)
	assert.Equal(t, "sql-migrate-config", status[0].Name)
	require.Len(t, status[0].Migrations, 1)
	assert.False(t, status[0].Migrations[0].Applied)

	require.NoError(t, RunSQLMigrations(ctx))
	db := StdConfig("sql-migrate-config").MustSingleton()
	require.NotNil(t, db)
	t.Cleanup(func() { closeTestDB(t, db) })
	assert.True(t, db.Migrator().HasTable("cfg_items"))
	assert.True(t, db.Migrator().HasTable("cfg_goose_version"))
	assert.False(t, db.Migrator().HasTable("goose_db_version"))

	var buf bytes.Buffer
	require.NoError(t, WriteSQLMigrationStatus(ctx, &buf))
	assert.Contains(t, buf.String(), "database sql-migrate-config (dialect=sqlite, dir="+migrationDir+"): 1 applied, 0 pending")
}

func TestSQLMigrationsIgnoreGooseGlobalRegistry(t *testing.T) {
	resetSQLMigrationRegistry(t)
	calls := 0
	goose.AddNamedMigrationContext("202612170002_external.go", func(context.Context, *sql.Tx) error {
		calls++
		return nil
	}, nil)
	t.Cleanup(goose.ResetGlobalMigrations)

	dir := t.TempDir()
	writeSQLMigration(t, dir, "202612170001_init.sql", `-- +goose NO TRANSACTION
-- +goose Up
CREATE TABLE isolated_items (id INTEGER PRIMARY KEY);
`)
	loadRawMigrationTestConfig(t, `
[jupiter.database.isolated-a]
dsn = "file:isolated-a?mode=memory&cache=shared"
maxOpenConns = 1

[jupiter.database.isolated-b]
dsn = "file:isolated-b?mode=memory&cache=shared"
maxOpenConns = 1
`)
	for _, name := range []string{"isolated-a", "isolated-b"} {
		require.NoError(t, AddSQLMigrations(name, os.DirFS(dir)))
		db := StdConfig(name).MustSingleton()
		t.Cleanup(func() { closeTestDB(t, db) })
	}

	ctx := t.Context()
	require.NoError(t, RunSQLMigrations(ctx))
	assert.Zero(t, calls)
	statuses, err := SQLMigrationStatusAll(ctx)
	require.NoError(t, err)
	require.Len(t, statuses, 2)
	for _, status := range statuses {
		require.Len(t, status.Migrations, 1)
		assert.Equal(t, "202612170001_init.sql", status.Migrations[0].File)
		assert.True(t, status.Migrations[0].Applied)
	}
}

func TestSQLMigrationStatusWithReadOnlyDatabase(t *testing.T) {
	resetSQLMigrationRegistry(t)
	dir := t.TempDir()
	dsn := "file:" + filepath.Join(dir, "readonly.db")
	config := DefaultConfig()
	config.DSN = dsn
	db := config.MustBuild()
	require.NotNil(t, db)
	closeTestDB(t, db)

	loadMigrationTestConfig(t, "status-read-only", dsn+"?mode=ro")
	writeSQLMigration(t, dir, "202612170001_init.sql", `-- +goose Up
CREATE TABLE unused_items (id INTEGER PRIMARY KEY);
`)
	require.NoError(t, AddSQLMigrations("status-read-only", os.DirFS(dir)))

	statuses, err := SQLMigrationStatusAll(t.Context())
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.Len(t, statuses[0].Migrations, 1)
	assert.False(t, statuses[0].Migrations[0].Applied)
	db = StdConfig("status-read-only").MustSingleton()
	t.Cleanup(func() { closeTestDB(t, db) })
	assert.False(t, db.Migrator().HasTable(goose.DefaultTablename))
}

func TestSQLMigrationStatusReportsInvalidHistory(t *testing.T) {
	resetSQLMigrationRegistry(t)
	loadMigrationTestConfig(t, "status-invalid-history", "file:invalid-history?mode=memory&cache=shared")
	db := StdConfig("status-invalid-history").MustSingleton()
	t.Cleanup(func() { closeTestDB(t, db) })
	require.NoError(t, db.Exec("CREATE TABLE goose_db_version (version_id INTEGER)").Error)
	require.NoError(t, db.Exec(`CREATE TABLE goose_db_version_dirty (
		guard_id INTEGER PRIMARY KEY, version_id INTEGER, batch_id TEXT, direction TEXT, filename TEXT
	)`).Error)
	require.NoError(t, db.Exec("INSERT INTO goose_db_version_dirty VALUES (1, 202612170001, 'test-batch', 'up', '202612170001_init.sql')").Error)
	dir := t.TempDir()
	writeSQLMigration(t, dir, "202612170001_init.sql", "-- +goose Up\nSELECT 1;\n")
	require.NoError(t, AddSQLMigrations("status-invalid-history", os.DirFS(dir)))

	statuses, err := SQLMigrationStatusAll(t.Context())
	require.ErrorContains(t, err, "no such column: tstamp")
	require.Len(t, statuses, 1)
	assert.Empty(t, statuses[0].Migrations)
	assert.Contains(t, statuses[0].Dirty, "batch=test-batch")
	var output bytes.Buffer
	require.ErrorContains(t, WriteSQLMigrationStatus(t.Context(), &output), "no such column: tstamp")
	assert.Contains(t, output.String(), "batch=test-batch")
	assert.Contains(t, output.String(), "no such column: tstamp")
}

func TestSQLMigrationMySQLLockPoolUsesCachedConnection(t *testing.T) {
	const cachedDSN = "file:lock-pool-cached?mode=memory&cache=shared"
	const reloadedDSN = "file:lock-pool-reloaded?mode=memory&cache=shared"
	loadMigrationTestConfigWithExtra(t, "lock-pool", cachedDSN, "maxOpenConns = 1\n")
	db := StdConfig("lock-pool").MustSingleton()
	t.Cleanup(func() { closeTestDB(t, db) })
	require.NoError(t, db.Exec("CREATE TABLE cached_database (id INTEGER PRIMARY KEY)").Error)
	// Use SQLite behind the cached MySQL dialector to exercise the reopen path without TCP.
	cachedDialector := &gormmysql.Dialector{Config: &gormmysql.Config{DriverName: "sqlite", DSN: cachedDSN}}
	db.Dialector = cachedDialector
	cfg.Set("jupiter.database.lock-pool.dsn", reloadedDSN)
	target := &sqlMigrationTarget{config: StdConfig("lock-pool")}
	require.Equal(t, reloadedDSN, target.config.DSN)

	applicationPool, dialector, err := target.openDB()
	require.NoError(t, err)
	require.Same(t, cachedDialector, dialector)
	migrationPool, err := openMySQLLockPool(dialector, target.config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = migrationPool.Close() })
	assert.NotSame(t, applicationPool, migrationPool)
	assert.Equal(t, 1, applicationPool.Stats().MaxOpenConnections)
	assert.Equal(t, 2, migrationPool.Stats().MaxOpenConnections)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	first, err := migrationPool.Conn(ctx)
	require.NoError(t, err)
	defer first.Close()
	var count int
	require.NoError(t, migrationPool.QueryRowContext(ctx, "SELECT count(*) FROM cached_database").Scan(&count))

	cachedDialector.Conn = applicationPool
	unreopenable, err := openMySQLLockPool(cachedDialector, nil)
	require.ErrorContains(t, err, "can be reopened from its DSN")
	require.Nil(t, unreopenable)
}

// TestSQLMigrationsConfigErrorNoPanic 验证数据库配置缺失或 DSN 为空时返回错误而不是 panic。
func TestSQLMigrationsConfigErrorNoPanic(t *testing.T) {
	resetSQLMigrationRegistry(t)
	cfg.Reset()

	dir := t.TempDir()
	writeSQLMigration(t, dir, "202612170001_init.sql", `-- +goose Up
CREATE TABLE should_not_run (id INTEGER PRIMARY KEY);
`)

	require.NoError(t, AddSQLMigrations("sql-migrate-missing-config", os.DirFS(dir)))
	err := RunSQLMigrations(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")

	resetSQLMigrationRegistry(t)
	loadMigrationTestConfig(t, "sql-migrate-empty-dsn", "")
	require.NoError(t, AddSQLMigrations("sql-migrate-empty-dsn", os.DirFS(dir)))
	err = RunSQLMigrations(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty dsn")
}

// TestSQLMigrationFilterArgs 验证 migration:run/status 子命令参数解析。
func TestSQLMigrationFilterArgs(t *testing.T) {
	assert.Equal(t, []string{"mysql", "postgres"}, migrationFilterArgs("migration:run", []string{"mysql", "postgres"}))
	assert.Equal(t, []string{"mysql"}, migrationFilterArgs("migration:status", []string{"mysql"}))
	assert.Equal(t, []string{"mysql"}, migrationFilterArgs("run", []string{"migration:run", "mysql"}))
	assert.Nil(t, migrationFilterArgs("", nil))
	assert.Nil(t, migrationFilterArgs("serve", []string{"mysql"}))
	assert.Nil(t, migrationFilterArgs("run", []string{"migration:run"}))
}

// TestSQLMigrationMultiDatabaseFilter 验证多数据源场景下的按配置名筛选、独立目录与输出标识。
func TestSQLMigrationMultiDatabaseFilter(t *testing.T) {
	resetSQLMigrationRegistry(t)

	base := t.TempDir()
	migrationDirA := filepath.Join(base, "database", "a")
	migrationDirB := filepath.Join(base, "database", "b")
	require.NoError(t, os.MkdirAll(migrationDirA, 0o700))
	require.NoError(t, os.MkdirAll(migrationDirB, 0o700))
	writeSQLMigration(t, migrationDirA, "202612170001_init.sql", `-- +goose Up
CREATE TABLE multi_a (id INTEGER PRIMARY KEY);
`)
	writeSQLMigration(t, migrationDirB, "202612170001_init.sql", `-- +goose Up
CREATE TABLE multi_b (id INTEGER PRIMARY KEY);
`)
	dsnA := "file:" + filepath.Join(base, "a.db") + "?_pragma=busy_timeout(5000)"
	dsnB := "file:" + filepath.Join(base, "b.db") + "?_pragma=busy_timeout(5000)"
	content := fmt.Sprintf(`
[jupiter.database.multi-a]
dsn = %q
retry = 0
migrationDir = %q
migrationVerbose = false

[jupiter.database.multi-b]
dsn = %q
retry = 0
migrationDir = %q
migrationVerbose = false
`, dsnA, migrationDirA, dsnB, migrationDirB)
	loadRawMigrationTestConfig(t, content)

	assert.Equal(t, []string{"multi-a", "multi-b"}, sqlMigrationNames())
	selected, err := selectSQLMigrationNames([]string{"multi-b", "multi-a", "multi-b"})
	require.NoError(t, err)
	assert.Equal(t, []string{"multi-a", "multi-b"}, selected)
	_, err = selectSQLMigrationNames([]string{"missing"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown sql migration database")
	assert.Contains(t, err.Error(), "multi-a, multi-b")

	ctx := context.Background()
	statuses, err := SQLMigrationStatusAll(ctx, "multi-b")
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	assert.Equal(t, "multi-b", statuses[0].Name)
	assert.Equal(t, "sqlite", statuses[0].Dialect)
	assert.Equal(t, migrationDirB, statuses[0].Dir)
	assert.Empty(t, statuses[0].Error)
	require.Len(t, statuses[0].Migrations, 1)
	assert.False(t, statuses[0].Migrations[0].Applied)

	err = RunSQLMigrations(ctx, "missing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown sql migration database")

	// 只迁移 multi-a，multi-b 应保持不变
	require.NoError(t, RunSQLMigrations(ctx, "multi-a"))
	dbA := StdConfig("multi-a").MustSingleton()
	dbB := StdConfig("multi-b").MustSingleton()
	require.NotNil(t, dbA)
	require.NotNil(t, dbB)
	t.Cleanup(func() {
		closeTestDB(t, dbA)
		closeTestDB(t, dbB)
	})
	assert.True(t, dbA.Migrator().HasTable("multi_a"))
	assert.False(t, dbB.Migrator().HasTable("multi_b"))

	var buf bytes.Buffer
	require.NoError(t, WriteSQLMigrationStatus(ctx, &buf, "multi-a"))
	out := buf.String()
	assert.Contains(t, out, "database multi-a (dialect=sqlite, dir="+migrationDirA+"): 1 applied, 0 pending")
	assert.NotContains(t, out, "multi-b")

	// 不传参数时迁移全部数据源，已执行的 multi-a 自动跳过，multi-b 被迁移
	require.NoError(t, RunSQLMigrations(ctx))
	assert.True(t, dbB.Migrator().HasTable("multi_b"))

	// 未知筛选名在 status 输出中直接返回错误，不打印 "no sql migrations registered"
	var unknownBuf bytes.Buffer
	err = WriteSQLMigrationStatus(ctx, &unknownBuf, "missing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown sql migration database")
	assert.Empty(t, unknownBuf.String())
}

// TestSQLMigrationRunFailFast 验证多数据源迁移按配置名升序执行、失败即停并列出未执行数据源。
func TestSQLMigrationRunFailFast(t *testing.T) {
	resetSQLMigrationRegistry(t)

	base := t.TempDir()
	badDir := filepath.Join(base, "database", "bad")
	goodDir := filepath.Join(base, "database", "good")
	require.NoError(t, os.MkdirAll(badDir, 0o700))
	require.NoError(t, os.MkdirAll(goodDir, 0o700))
	writeSQLMigration(t, badDir, "202612170001_init.sql", `-- +goose Up
CREATE TABLE bad_items (id INTEGER PRIMARY KEY);
`)
	writeSQLMigration(t, goodDir, "202612170001_init.sql", `-- +goose Up
CREATE TABLE good_items (id INTEGER PRIMARY KEY);
`)
	dsnGood := "file:" + filepath.Join(base, "good.db") + "?_pragma=busy_timeout(5000)"
	content := fmt.Sprintf(`
[jupiter.database.01-bad]
dsn = ""
retry = 0
migrationDir = %q
migrationVerbose = false

[jupiter.database.02-good]
dsn = %q
retry = 0
migrationDir = %q
migrationVerbose = false
`, badDir, dsnGood, goodDir)
	loadRawMigrationTestConfig(t, content)

	ctx := context.Background()
	err := RunSQLMigrations(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sql migrate database 01-bad")
	assert.Contains(t, err.Error(), "empty dsn")
	assert.Contains(t, err.Error(), "remaining databases not executed: 02-good")

	dbGood := StdConfig("02-good").MustSingleton()
	require.NotNil(t, dbGood)
	t.Cleanup(func() { closeTestDB(t, dbGood) })
	assert.False(t, dbGood.Migrator().HasTable("good_items"))

	// 修复/跳过失败数据源后，可通过筛选只迁剩余数据源
	require.NoError(t, RunSQLMigrations(ctx, "02-good"))
	assert.True(t, dbGood.Migrator().HasTable("good_items"))
}

// TestSQLMigrationStatusPartialFailure 验证 status 单库失败不阻塞其他数据源展示，并返回汇总错误。
func TestSQLMigrationStatusPartialFailure(t *testing.T) {
	resetSQLMigrationRegistry(t)

	base := t.TempDir()
	badDir := filepath.Join(base, "database", "bad-status")
	goodDir := filepath.Join(base, "database", "good-status")
	require.NoError(t, os.MkdirAll(badDir, 0o700))
	require.NoError(t, os.MkdirAll(goodDir, 0o700))
	writeSQLMigration(t, badDir, "202612170001_init.sql", `-- +goose Up
CREATE TABLE bad_status_items (id INTEGER PRIMARY KEY);
`)
	writeSQLMigration(t, goodDir, "202612170001_init.sql", `-- +goose Up
CREATE TABLE good_status_items (id INTEGER PRIMARY KEY);
`)
	dsnGood := "file:" + filepath.Join(base, "good-status.db") + "?_pragma=busy_timeout(5000)"
	content := fmt.Sprintf(`
[jupiter.database.01-bad-status]
dsn = ""
retry = 0
migrationDir = %q
migrationVerbose = false

[jupiter.database.02-good-status]
dsn = %q
retry = 0
migrationDir = %q
migrationVerbose = false
`, badDir, dsnGood, goodDir)
	loadRawMigrationTestConfig(t, content)
	dbGood := StdConfig("02-good-status").MustSingleton()
	require.NotNil(t, dbGood)
	t.Cleanup(func() { closeTestDB(t, dbGood) })

	ctx := context.Background()
	results, err := SQLMigrationStatusAll(ctx)
	require.Error(t, err)
	require.Len(t, results, 2)

	assert.Equal(t, "01-bad-status", results[0].Name)
	assert.Equal(t, "unknown", results[0].Dialect)
	assert.Equal(t, badDir, results[0].Dir)
	assert.NotEmpty(t, results[0].Error)
	assert.Contains(t, results[0].Error, "empty dsn")

	assert.Equal(t, "02-good-status", results[1].Name)
	assert.Equal(t, "sqlite", results[1].Dialect)
	assert.Equal(t, goodDir, results[1].Dir)
	assert.Empty(t, results[1].Error)
	require.Len(t, results[1].Migrations, 1)
	assert.False(t, results[1].Migrations[0].Applied)

	var buf bytes.Buffer
	err = WriteSQLMigrationStatus(ctx, &buf)
	require.Error(t, err)
	out := buf.String()
	assert.Contains(t, out, "database 01-bad-status (dialect=unknown, dir="+badDir+"): error: ")
	assert.Contains(t, out, "database 02-good-status (dialect=sqlite, dir="+goodDir+"): 0 applied, 1 pending")
	assert.Contains(t, out, "202612170001_init.sql")
}
