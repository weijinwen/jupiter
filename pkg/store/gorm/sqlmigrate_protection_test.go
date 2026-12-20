package gorm

import (
	"bytes"
	"context"
	"io"
	"strings"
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
	for _, attempt := range []func() error{
		func() error { return RunSQLMigrations(ctx, name) },
		func() error { return UpToSQLMigration(ctx, name, 3) },
		func() error { return BaselineSQLMigrations(ctx, name, 1) },
		func() error { return RollbackSQLMigration(ctx, name) },
		func() error { return DownToSQLMigration(ctx, name, 0) },
	} {
		require.ErrorContains(t, attempt(), "dirty migration")
	}
	countRows(t, db, "t1", 1)
	require.Error(t, RepairSQLMigration(ctx, name, 1, batch))
	require.Error(t, RepairSQLMigration(ctx, name, 2, "another"))
	require.Error(t, runMigrationAction(ctx, io.Discard, "repair", []string{"2", batch, name}))
	require.NoError(t, db.Exec("CREATE TRIGGER reject_repair BEFORE INSERT ON versions_audit WHEN NEW.direction='repair' BEGIN SELECT RAISE(IGNORE); END;").Error)
	require.Error(t, RepairSQLMigration(ctx, name, 2, batch))
	countRows(t, db, "versions_dirty", 1)
	require.NoError(t, db.Exec("DROP TRIGGER reject_repair").Error)
	require.NoError(t, db.Exec("DELETE FROM t1").Error)
	require.NoError(t, db.Exec("CREATE TABLE missing(id INTEGER)").Error)
	require.NoError(t, runMigrationAction(ctx, io.Discard, "repair", []string{"2", batch, name, "confirm-retry"}))
	require.Error(t, RepairSQLMigration(ctx, name, 2, batch))
	countRows(t, db, "versions_dirty", 0)
	countRows(t, db, "versions_audit WHERE direction='repair'", 1)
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

func TestMigrationBaselineSurvivesAuditLoss(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	for i := 1; i <= 3; i++ {
		changeFile(t, dir, i)
	}
	require.NoError(t, BaselineSQLMigrations(ctx, name, 2))
	countRows(t, db, "versions_baseline", 2)
	require.NoError(t, db.Exec("DROP TABLE versions_baseline").Error)
	require.ErrorContains(t, WriteSQLRollbackPlan(ctx, io.Discard, name), "baseline")
	require.False(t, db.Migrator().HasTable("versions_baseline"))
	require.NoError(t, RunSQLMigrations(ctx, name))
	countRows(t, db, "versions_baseline", 2)
	require.NoError(t, db.Exec("DROP TABLE versions_audit").Error)
	require.ErrorContains(t, WriteSQLRollbackPlan(ctx, io.Discard, name, 0), "baseline")
	require.ErrorContains(t, DownToSQLMigration(ctx, name, 1), "baseline")
	require.True(t, db.Migrator().HasTable("t3"))
	require.False(t, db.Migrator().HasTable("versions_audit"))
	require.NoError(t, RollbackSQLMigration(ctx, name))
	require.ErrorContains(t, RollbackSQLMigration(ctx, name), "baseline")
}

func TestMigrationRollbackPlanReadOnly(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	for i := 1; i <= 3; i++ {
		changeFile(t, dir, i)
	}
	require.NoError(t, RunSQLMigrations(ctx, name))
	require.NoError(t, db.Exec("DROP TABLE versions_dirty").Error)
	var out bytes.Buffer
	require.NoError(t, runMigrationAction(ctx, &out, "rollback-plan", []string{"1", name}))
	report := out.String()
	require.Contains(t, report, "[high] DROP")
	require.Contains(t, report, "[down] 3 3_table.sql")
	require.Contains(t, report, "DROP TABLE t2;")
	require.Less(t, strings.Index(report, "DROP TABLE t3;"), strings.Index(report, "DROP TABLE t2;"))
	require.NotContains(t, report, "CREATE TABLE")
	require.NotContains(t, report, "DROP TABLE t1")
	require.False(t, db.Migrator().HasTable("versions_dirty"))
	countRows(t, db, "versions_audit", 3)
	require.True(t, db.Migrator().HasTable("t3"))
	out.Reset()
	require.NoError(t, runMigrationAction(ctx, &out, "rollback-plan", []string{name}))
	require.NotContains(t, out.String(), "t2;")
	require.Error(t, WriteSQLRollbackPlan(ctx, &out, name, 4))
	require.Error(t, WriteSQLRollbackPlan(ctx, &out, name, -1))
}

func TestMigrationLint(t *testing.T) {
	resetSQLMigrationRegistry(t)
	const src = "-- +goose Up\nALTER TABLE foo ADD COLUMN a TEXT;\nDELETE FROM foo WHERE id=1;\n-- +goose Down\nTRUNCATE TABLE foo;\n"
	files := fstest.MapFS{"1_foo.sql": {Data: []byte(src)}}
	require.NoError(t, AddSQLMigrations("offline", files, WithSQLMigrationLint("block")))
	var out bytes.Buffer
	require.ErrorContains(t, runMigrationAction(t.Context(), &out, "lint", []string{"offline"}), "high-risk")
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
	require.NoError(t, UpToSQLMigration(ctx, name, 1))
	require.NoError(t, WriteSQLRollbackPlan(ctx, io.Discard, name))
	require.ErrorContains(t, RollbackSQLMigration(ctx, name), "high-risk")
	require.True(t, db.Migrator().HasTable("t1"))
}

func TestMigrationBaselineBackfillMustPersist(t *testing.T) {
	name, db, dir := changeDB(t, "")
	changeFile(t, dir, 1)
	require.NoError(t, BaselineSQLMigrations(t.Context(), name, 1))
	require.NoError(t, db.Exec("DELETE FROM versions_baseline").Error)
	require.NoError(t, db.Exec("CREATE TRIGGER skip_baseline BEFORE INSERT ON versions_baseline BEGIN SELECT RAISE(IGNORE); END").Error)
	changeFile(t, dir, 2)
	require.ErrorContains(t, RunSQLMigrations(t.Context(), name), "baseline backfill incomplete")
	require.False(t, db.Migrator().HasTable("t2"))
	require.NoError(t, db.Exec("DROP TRIGGER skip_baseline").Error)
	require.NoError(t, RunSQLMigrations(t.Context(), name))
	countRows(t, db, "versions_baseline", 1)
}

func TestMigrationGuardTransitions(t *testing.T) {
	name, db, dir := changeDB(t, "")
	for _, file := range []string{"1_a.sql", "2_b.sql"} {
		writeSQLMigration(t, dir, file, "-- +goose NO TRANSACTION\n-- +goose Up\nSELECT 1;\n-- +goose Down\nSELECT 2;\n")
	}
	require.NoError(t, RunSQLMigrations(t.Context(), name))
	countRows(t, db, "versions_dirty", 0)
	require.NoError(t, db.Exec("CREATE TRIGGER reject_last BEFORE INSERT ON versions_audit WHEN NEW.direction='down' AND NEW.version_id=1 AND NEW.status='success' BEGIN SELECT RAISE(IGNORE); END").Error)
	require.ErrorContains(t, DownToSQLMigration(t.Context(), name, 0), "affected 0 rows")
	countRows(t, db, "versions_dirty WHERE version_id=1 AND direction='down'", 1)
	countRows(t, db, "versions WHERE version_id=2", 0)
	countRows(t, db, "versions WHERE version_id=1", 1)
}
