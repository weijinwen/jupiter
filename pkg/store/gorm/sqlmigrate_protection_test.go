package gorm

import (
	"bytes"
	"context"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func TestMigrationDirtyRecovery(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	writeSQLMigration(t, dir, "2_add.sql", "-- +goose NO TRANSACTION\n-- +goose Up\nINSERT INTO t1 VALUES (1);\nINSERT INTO missing VALUES (1);\n-- +goose Down\nDELETE FROM t1;\n")
	changeFile(t, dir, 3)
	require.ErrorContains(t, RunSQLMigrations(ctx, name), "missing")
	countRows(t, db, "t1", 1)
	require.False(t, db.Migrator().HasTable("t3"))
	var batch string
	require.NoError(t, db.Raw("SELECT batch_id FROM versions_dirty WHERE version_id=2 AND direction='up'").Row().Scan(&batch))
	var report bytes.Buffer
	require.NoError(t, WriteSQLMigrationStatus(ctx, &report, name))
	require.Contains(t, report.String(), "batch="+batch)
	require.ErrorContains(t, RunSQLMigrations(ctx, name), "dirty migration")
	countRows(t, db, "t1", 1)
	countRows(t, db, "versions_dirty", 1)
	// 模拟人工恢复业务数据及对应批次的元数据。
	require.NoError(t, db.Exec("DELETE FROM t1").Error)
	require.NoError(t, db.Exec("CREATE TABLE missing(id INTEGER)").Error)
	require.NoError(t, db.Exec("DELETE FROM versions_dirty WHERE guard_id=1 AND version_id=2 AND batch_id=?", batch).Error)
	countRows(t, db, "versions WHERE version_id=2", 0)
	require.NoError(t, RunSQLMigrations(ctx, name))
	countRows(t, db, "t1", 1)
	countRows(t, db, "versions_dirty", 0)
	require.True(t, db.Migrator().HasTable("t3"))
}

func TestMigrationGuardMustPersist(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	require.NoError(t, RunSQLMigrations(ctx, name))
	require.NoError(t, db.Exec("CREATE TRIGGER skip_guard BEFORE INSERT ON versions_dirty BEGIN SELECT RAISE(IGNORE); END").Error)
	writeSQLMigration(t, dir, "2_change.sql", "-- +goose NO TRANSACTION\n-- +goose Up\nINSERT INTO t1 VALUES (1);\n")
	require.ErrorContains(t, RunSQLMigrations(ctx, name), "affected 0 rows")
	countRows(t, db, "t1", 0)
}

func TestMigrationLint(t *testing.T) {
	resetSQLMigrationRegistry(t)
	const src = "-- +goose Up\nALTER TABLE foo ADD COLUMN a TEXT;\nDELETE FROM foo WHERE id=1;\n-- +goose Down\nTRUNCATE TABLE foo;\n"
	files := fstest.MapFS{"1_foo.sql": {Data: []byte(src)}}
	require.NoError(t, AddSQLMigrations("offline", files, WithSQLMigrationLint("block")))
	var out bytes.Buffer
	require.ErrorContains(t, WriteSQLMigrationLint(t.Context(), &out, "offline"), "high-risk")
	require.Contains(t, out.String(), "up [medium] ALTER")
	require.Contains(t, out.String(), "down [high] TRUNCATE")
	require.NotContains(t, out.String(), "DELETE")
	require.Error(t, AddSQLMigrations("invalid", files, WithSQLMigrationLint("typo")))
	require.Empty(t, sqlRisks("/* DROP */ SELECT 'DELETE FROM t;', \"DROP\", $$TRUNCATE$$; -- DROP\n UPDATE t SET x=1 WHERE id=2;"))
	require.Empty(t, sqlRisks("SELECT * FROM t FOR UPDATE; CREATE TABLE t (id INTEGER REFERENCES a(id) ON DELETE CASCADE ON UPDATE CASCADE);"))
	require.Len(t, sqlRisks("delete from t /* WHERE x=1 */; UPDATE t SET c=(SELECT c FROM b WHERE b.x=1); DROP TABLE t;"), 3)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, WriteSQLMigrationLint(ctx, &out, "offline"), context.Canceled)
}

func TestMigrationLintPreflightDirection(t *testing.T) {
	name, db, dir := changeDB(t, "migrationLint=\"block\"")
	ctx := t.Context()
	changeFile(t, dir, 1)
	writeSQLMigration(t, dir, "2_change.sql", "-- +goose Up\nDELETE FROM t1;\n")
	require.ErrorContains(t, RunSQLMigrations(ctx, name), "high-risk")
	require.False(t, db.Migrator().HasTable("versions"))
	// 文件 1 的 Down 中含 DROP，不影响正常升级。
	writeSQLMigration(t, dir, "2_change.sql", "-- +goose Up\nDELETE FROM t1 WHERE id=1;\n")
	require.NoError(t, RunSQLMigrations(ctx, name))
	require.True(t, db.Migrator().HasTable("t1"))
}

func TestMigrationGuardTransitions(t *testing.T) {
	name, db, dir := changeDB(t, "")
	for _, file := range []string{"1_a.sql", "2_b.sql"} {
		writeSQLMigration(t, dir, file, "-- +goose NO TRANSACTION\n-- +goose Up\nSELECT 1;\n-- +goose Down\nSELECT 2;\n")
	}
	require.NoError(t, RunSQLMigrations(t.Context(), name))
	countRows(t, db, "versions_dirty", 0)
	writeSQLMigration(t, dir, "3_c.sql", "-- +goose NO TRANSACTION\n-- +goose Up\nSELECT 3;\n")
	writeSQLMigration(t, dir, "4_d.sql", "-- +goose NO TRANSACTION\n-- +goose Up\nSELECT 4;\n")
	require.NoError(t, db.Exec("CREATE TRIGGER reject_last BEFORE INSERT ON versions_audit WHEN NEW.version_id=4 AND NEW.status='success' BEGIN SELECT RAISE(IGNORE); END").Error)
	require.ErrorContains(t, RunSQLMigrations(t.Context(), name), "affected 0 rows")
	countRows(t, db, "versions_dirty WHERE version_id=4 AND direction='up'", 1)
	countRows(t, db, "versions WHERE version_id=3", 1)
	countRows(t, db, "versions WHERE version_id=4", 0)
}
