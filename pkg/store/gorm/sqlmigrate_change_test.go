package gorm

import (
	"crypto/rand"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func changeDB(t *testing.T, extra string) (string, *DB, string) {
	t.Helper()
	resetSQLMigrationRegistry(t)
	dir := t.TempDir()
	name := t.Name() + rand.Text()
	loadMigrationTestConfigWithExtra(t, name, "file:"+name+"?mode=memory&cache=shared", fmt.Sprintf("migrationDir = %q\nmigrationTable = \"versions\"\nmigrationVerbose = false\n%s", dir, extra))
	db := StdConfig(name).MustSingleton()
	t.Cleanup(func() { closeTestDB(t, db) })
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	return name, db, dir
}

func changeFile(t *testing.T, dir string, version int) {
	t.Helper()
	writeSQLMigration(t, dir, fmt.Sprintf("%d_table.sql", version), fmt.Sprintf("-- +goose Up\nCREATE TABLE t%d (id INTEGER);\n-- +goose Down\nDROP TABLE t%d;\n", version, version))
}

func countRows(t *testing.T, db *DB, query string, want int) {
	t.Helper()
	var n int
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM "+query).Row().Scan(&n))
	require.Equal(t, want, n, query)
}

func TestMigrationRunSkipsAppliedFiles(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	for i := 1; i <= 3; i++ {
		changeFile(t, dir, i)
	}
	require.NoError(t, RunSQLMigrations(ctx, name))
	require.NoError(t, RunSQLMigrations(ctx, name))
	for _, table := range []string{"t1", "t2", "t3"} {
		require.True(t, db.Migrator().HasTable(table))
	}
	require.False(t, db.Migrator().HasTable("versions_baseline"))
	countRows(t, db, "versions_checksums", 3)
	countRows(t, db, "versions_audit", 3)
	countRows(t, db, "(SELECT DISTINCT batch_id FROM versions_audit)", 1)
	countRows(t, db, "versions_audit WHERE direction='up' AND length(checksum)=64 AND hostname<>'' AND executed_at>0 AND duration_ms>=0", 3)
}

func TestMigrationPreservesLegacyHistory(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	require.NoError(t, RunSQLMigrations(ctx, name))
	// 模拟旧版已登记的版本和审计，升级时不得重跑 SQL 或改写旧记录。
	require.NoError(t, db.Exec("UPDATE versions_audit SET direction='baseline' WHERE version_id=1").Error)
	require.NoError(t, db.Exec("CREATE TABLE versions_baseline (version_id BIGINT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO versions_baseline VALUES (1)").Error)

	changeFile(t, dir, 2)
	require.NoError(t, RunSQLMigrations(ctx, name))
	countRows(t, db, "versions_baseline WHERE version_id=1", 1)
	countRows(t, db, "versions_checksums", 2)
	countRows(t, db, "versions_audit WHERE direction='baseline' AND version_id=1", 1)
	countRows(t, db, "versions_audit WHERE direction='up' AND version_id=2", 1)
}

func TestMigrationHistoryChangedAfterPreflight(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	changeFile(t, dir, 2)
	target, err := planTarget(ctx, name, io.Discard)
	require.NoError(t, err)
	// 模拟另一个进程在预检后完成第一个版本，第二个仍待执行。
	require.NoError(t, db.Exec("CREATE TABLE versions (id INTEGER PRIMARY KEY, version_id INTEGER, is_applied INTEGER, tstamp TIMESTAMP DEFAULT CURRENT_TIMESTAMP)").Error)
	require.NoError(t, db.Exec("INSERT INTO versions(version_id,is_applied) VALUES (0,1),(1,1)").Error)
	require.ErrorContains(t, runSQLMigrationDatabase(ctx, target), "history changed")
	require.False(t, db.Migrator().HasTable("t2"))
}

func TestMigrationOutOfOrder(t *testing.T) {
	name, db, dir := changeDB(t, "migrationAllowOutOfOrder = true")
	ctx := t.Context()
	changeFile(t, dir, 3)
	require.NoError(t, RunSQLMigrations(ctx, name))
	changeFile(t, dir, 2)
	require.NoError(t, RunSQLMigrations(ctx, name))
	require.True(t, db.Migrator().HasTable("t2"))
	countRows(t, db, "versions_checksums", 2)
	require.True(t, db.Migrator().HasTable("t3"))
}

func TestMigrationFailureAudit(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	writeSQLMigration(t, dir, "2_table.sql", "-- +goose Up\nCREATE TABLE t2 (id INTEGER);\nINSERT INTO missing VALUES (1);\n")
	require.ErrorContains(t, RunSQLMigrations(ctx, name), "missing")
	require.False(t, db.Migrator().HasTable("t2"))
	countRows(t, db, "versions_audit WHERE status='failed' AND version_id=2 AND error_message LIKE '%missing%'", 1)
	countRows(t, db, "(SELECT DISTINCT batch_id FROM versions_audit)", 1)
	writeSQLMigration(t, dir, "2_table.sql", "-- +goose NO TRANSACTION\n-- +goose Up\nSELECT 1;\n-- +goose Down\nSELECT 1;\n")
	require.NoError(t, RunSQLMigrations(ctx, name))
	countRows(t, db, "versions_checksums", 2)
	countRows(t, db, "versions_audit WHERE status='success' AND version_id=2", 1)
}

func TestMigrationAuditBatchAcrossDatabases(t *testing.T) {
	resetSQLMigrationRegistry(t)
	dir := t.TempDir()
	changeFile(t, dir, 1)
	first, second := "a"+rand.Text(), "b"+rand.Text()
	var cfg strings.Builder
	for _, name := range []string{first, second} {
		fmt.Fprintf(&cfg, "[jupiter.database.%s]\ndsn = \"file:%s?mode=memory&cache=shared\"\nmigrationDir = %q\n", name, name, dir)
	}
	loadRawMigrationTestConfig(t, cfg.String())
	a, b := StdConfig(first).MustSingleton(), StdConfig(second).MustSingleton()
	t.Cleanup(func() { closeTestDB(t, a); closeTestDB(t, b) })
	ctx := t.Context()
	require.NoError(t, RunSQLMigrations(ctx))
	var batch string
	require.NoError(t, a.Raw("SELECT batch_id FROM goose_db_version_audit").Row().Scan(&batch))
	require.NotEmpty(t, batch)
	changeFile(t, dir, 2)
	require.NoError(t, RunSQLMigrations(ctx, first))
	var otherBatch, nextBatch string
	require.NoError(t, b.Raw("SELECT batch_id FROM goose_db_version_audit WHERE version_id=1").Row().Scan(&otherBatch))
	require.Equal(t, batch, otherBatch)
	require.NoError(t, a.Raw("SELECT batch_id FROM goose_db_version_audit WHERE version_id=2").Row().Scan(&nextBatch))
	require.NotEmpty(t, nextBatch)
	require.NotEqual(t, batch, nextBatch)
	countRows(t, b, "goose_db_version_audit", 1)
}

func TestMigrationRunRejectsInvalidHistory(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	require.NoError(t, RunSQLMigrations(ctx, name))
	require.NoError(t, db.Exec("INSERT INTO versions (version_id, is_applied) VALUES (1, 1)").Error)
	require.ErrorContains(t, RunSQLMigrations(ctx, name), "duplicate")
	require.True(t, db.Migrator().HasTable("t1"))
	require.NoError(t, db.Exec("DELETE FROM versions WHERE id=(SELECT MAX(id) FROM versions)").Error)
	require.NoError(t, db.Exec("UPDATE versions SET id=10 WHERE version_id=0").Error)
	require.ErrorContains(t, RunSQLMigrations(ctx, name), "zero version")
	require.True(t, db.Migrator().HasTable("t1"))
}

func TestMigrationRejectsInactiveHistory(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	require.NoError(t, db.Exec("CREATE TABLE versions (id INTEGER PRIMARY KEY, version_id INTEGER, is_applied BOOLEAN, tstamp TIMESTAMP DEFAULT CURRENT_TIMESTAMP)").Error)
	require.NoError(t, db.Exec("INSERT INTO versions(version_id,is_applied) VALUES (0,1),(1,0)").Error)

	const expected = "migration history version 1 is not marked applied"
	require.ErrorContains(t, WriteSQLMigrationPlan(ctx, io.Discard, name), expected)
	statuses, err := SQLMigrationStatusAll(ctx, name)
	require.ErrorContains(t, err, expected)
	require.Len(t, statuses, 1)
	require.Empty(t, statuses[0].Migrations)
	require.ErrorContains(t, RunSQLMigrations(ctx, name), expected)
	require.False(t, db.Migrator().HasTable("t1"))
	require.False(t, db.Migrator().HasTable("versions_checksums"))
}

func TestMigrationRejectsIgnoredMetadataWrites(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	require.NoError(t, RunSQLMigrations(ctx, name))
	changeFile(t, dir, 2)
	for _, event := range []string{"INSERT ON versions", "INSERT ON versions_checksums", "INSERT ON versions_audit WHEN NEW.status='success'"} {
		require.NoError(t, db.Exec("CREATE TRIGGER skip_write BEFORE "+event+" BEGIN SELECT RAISE(IGNORE); END;").Error)
		require.ErrorContains(t, RunSQLMigrations(ctx, name), "affected 0 rows")
		require.False(t, db.Migrator().HasTable("t2"))
		countRows(t, db, "versions WHERE version_id=1", 1)
		countRows(t, db, "versions_checksums", 1)
		require.NoError(t, db.Exec("DROP TRIGGER skip_write").Error)
	}
	countRows(t, db, "versions_audit WHERE status='failed'", 3)
	require.NoError(t, RunSQLMigrations(ctx, name))
	require.True(t, db.Migrator().HasTable("t2"))
}
