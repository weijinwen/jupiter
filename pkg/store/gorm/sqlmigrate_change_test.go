package gorm

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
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

func TestMigrationVersionLifecycle(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	var out bytes.Buffer
	require.NoError(t, WriteSQLMigrationHistory(ctx, &out))
	require.NoError(t, WriteSQLMigrationVersion(ctx, &out, name))
	require.Contains(t, out.String(), "version: 0")
	for _, table := range []string{"versions", "versions_checksums", "versions_audit"} {
		require.False(t, db.Migrator().HasTable(table))
	}
	for i := 1; i <= 3; i++ {
		changeFile(t, dir, i)
	}
	require.ErrorIs(t, RollbackSQLMigration(ctx, name), goose.ErrNoNextVersion)
	require.ErrorContains(t, UpToSQLMigration(ctx, name, 22), "unknown target")
	require.False(t, db.Migrator().HasTable("versions"))
	require.NoError(t, runMigrationAction(ctx, &out, "up-to", []string{"2", name}))
	require.True(t, db.Migrator().HasTable("t2"))
	require.False(t, db.Migrator().HasTable("t3"))
	require.ErrorContains(t, UpToSQLMigration(ctx, name, 1), "below")
	require.ErrorContains(t, DownToSQLMigration(ctx, name, 3), "not applied")
	require.NoError(t, UpToSQLMigration(ctx, name, 2))
	countRows(t, db, "versions_audit", 2)
	countRows(t, db, "(SELECT DISTINCT batch_id FROM versions_audit)", 1)
	require.NoError(t, runMigrationAction(ctx, &out, "rollback", []string{name}))
	require.False(t, db.Migrator().HasTable("t2"))
	countRows(t, db, "versions_checksums", 1)
	require.NoError(t, RunSQLMigrations(ctx, name))
	require.NoError(t, runMigrationAction(ctx, &out, "down-to", []string{"1", name}))
	require.False(t, db.Migrator().HasTable("t3"))
	require.False(t, db.Migrator().HasTable("t2"))
	require.True(t, db.Migrator().HasTable("t1"))
	require.NoError(t, runMigrationAction(ctx, &out, "version", []string{name}))
	require.Contains(t, out.String(), "version: 1")
	require.NoError(t, runMigrationAction(ctx, &out, "history", nil))
	require.Contains(t, out.String(), "down 3 \"3_table.sql\" [success]")
	require.Contains(t, out.String(), "up 2")
	countRows(t, db, "versions_audit WHERE length(checksum)=64 AND hostname<>'' AND executed_at>0 AND duration_ms>=0", 7)
	countRows(t, db, "(SELECT DISTINCT batch_id FROM versions_audit)", 4)
	require.NoError(t, DownToSQLMigration(ctx, name, 0))
	countRows(t, db, "versions_checksums", 0)
	require.NoError(t, RunSQLMigrations(ctx))
}

func TestMigrationBaseline(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	for i := 1; i <= 3; i++ {
		changeFile(t, dir, i)
	}
	require.NoError(t, db.Exec("CREATE TABLE t1 (original INTEGER)").Error)
	require.Error(t, BaselineSQLMigrations(ctx, name, 0))
	require.Error(t, BaselineSQLMigrations(ctx, name, 4))
	require.NoError(t, runMigrationAction(ctx, io.Discard, "baseline", []string{"2", name}))
	require.True(t, db.Migrator().HasColumn("t1", "original"))
	require.False(t, db.Migrator().HasTable("t2"))
	countRows(t, db, "versions_checksums", 2)
	countRows(t, db, "versions_audit WHERE direction='baseline'", 2)
	require.ErrorContains(t, BaselineSQLMigrations(ctx, name, 3), "empty")
	require.NoError(t, RunSQLMigrations(ctx))
	require.True(t, db.Migrator().HasTable("t3"))
	require.ErrorContains(t, DownToSQLMigration(ctx, name, 1), "baseline")
	require.True(t, db.Migrator().HasTable("t3"))
	require.NoError(t, DownToSQLMigration(ctx, name, 2))
	require.ErrorContains(t, RollbackSQLMigration(ctx, name), "baseline")
	writeSQLMigration(t, dir, "1_table.sql", "-- +goose Up\nSELECT 1;\n")
	require.ErrorContains(t, RunSQLMigrations(ctx), "checksum mismatch")
}

func TestMigrationRollbackPreflight(t *testing.T) {
	name, db, dir := changeDB(t, "")
	writeSQLMigration(t, dir, "1_table.sql", "-- +goose Up\nSELECT 1;\n-- +goose Down\n-- TODO\n")
	changeFile(t, dir, 2)
	ctx := t.Context()
	require.NoError(t, RunSQLMigrations(ctx))
	require.ErrorContains(t, DownToSQLMigration(ctx, name, 0), "empty Down")
	require.True(t, db.Migrator().HasTable("t2"))
	changeFile(t, dir, 3)
	target, err := planTarget(ctx, name, io.Discard)
	require.NoError(t, err)
	target.change = migrationChange{command: "rollback"}
	require.NoError(t, target.validateChange(ctx))
	require.NoError(t, RunSQLMigrations(ctx))
	require.ErrorContains(t, runSQLMigrationDatabase(ctx, target), "history changed")
	require.True(t, db.Migrator().HasTable("t3"))
}

func TestMigrationOutOfOrder(t *testing.T) {
	name, db, dir := changeDB(t, "migrationAllowOutOfOrder = true")
	ctx := t.Context()
	changeFile(t, dir, 3)
	require.NoError(t, RunSQLMigrations(ctx))
	changeFile(t, dir, 2)
	require.NoError(t, RunSQLMigrations(ctx))
	require.ErrorContains(t, DownToSQLMigration(ctx, name, 2), "out-of-order")
	require.NoError(t, RollbackSQLMigration(ctx, name))
	require.False(t, db.Migrator().HasTable("t2"))
	require.True(t, db.Migrator().HasTable("t3"))
}

func TestMigrationFailureAudit(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	writeSQLMigration(t, dir, "2_table.sql", "-- +goose Up\nCREATE TABLE t2 (id INTEGER);\nINSERT INTO missing VALUES (1);\n")
	require.ErrorContains(t, RunSQLMigrations(ctx), "missing")
	require.False(t, db.Migrator().HasTable("t2"))
	countRows(t, db, "versions_audit WHERE status='failed' AND version_id=2 AND error_message LIKE '%missing%'", 1)
	countRows(t, db, "(SELECT DISTINCT batch_id FROM versions_audit)", 1)
	writeSQLMigration(t, dir, "2_table.sql", "-- +goose NO TRANSACTION\n-- +goose Up\nSELECT 1;\n-- +goose Down\nSELECT 1;\n")
	require.NoError(t, RunSQLMigrations(ctx))
	require.NoError(t, db.Exec("CREATE TRIGGER reject_down BEFORE DELETE ON versions BEGIN SELECT RAISE(ABORT, 'reject down'); END;").Error)
	require.ErrorContains(t, RollbackSQLMigration(ctx, name), "reject down")
	countRows(t, db, "versions_checksums", 2)
	countRows(t, db, "versions_audit WHERE status='failed' AND direction='down'", 1)
	require.NoError(t, db.Exec("DROP TRIGGER reject_down").Error)
	require.ErrorContains(t, RollbackSQLMigration(ctx, name), "dirty migration")
	var batch string
	require.NoError(t, db.Raw("SELECT batch_id FROM versions_dirty WHERE direction='down'").Row().Scan(&batch))
	require.NoError(t, RepairSQLMigration(ctx, name, 2, batch))
	require.NoError(t, RollbackSQLMigration(ctx, name))
	countRows(t, db, "versions_checksums", 1)
	require.NoError(t, db.Exec("CREATE TRIGGER reject_audit BEFORE INSERT ON versions_audit WHEN NEW.status='success' BEGIN SELECT RAISE(ABORT, 'reject audit'); END;").Error)
	require.ErrorContains(t, RollbackSQLMigration(ctx, name), "reject audit")
	require.True(t, db.Migrator().HasTable("t1"))
	countRows(t, db, "versions_checksums", 1)
}

func TestMigrationActionArgs(t *testing.T) {
	for _, action := range []string{"rollback", "up-to", "down-to", "baseline", "version", "history"} {
		args := []string{"one", "two"}
		require.Equal(t, args, migrationFilterArgs("migration:"+action, args))
		require.Equal(t, args, migrationFilterArgs("run", append([]string{"migration:" + action}, args...)))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, runMigrationAction(ctx, io.Discard, action, args), context.Canceled)
		if action != "version" && action != "history" {
			require.ErrorContains(t, runMigrationAction(t.Context(), io.Discard, action, nil), "usage")
			require.Error(t, runMigrationAction(t.Context(), io.Discard, action, []string{"-1", "db"}))
			require.Error(t, runMigrationAction(t.Context(), io.Discard, action, []string{"1", "a", "b"}))
		}
	}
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
	var out bytes.Buffer
	require.NoError(t, runMigrationAction(ctx, &out, "history", []string{"batch=" + batch}))
	require.Equal(t, 2, strings.Count(out.String(), "batch="+batch))
	require.NotContains(t, out.String(), "2_table.sql")
	require.Error(t, runMigrationAction(ctx, &out, "history", []string{"batch="}))
}

func TestMigrationBaselineAtomic(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	changeFile(t, dir, 2)
	require.NoError(t, UpToSQLMigration(ctx, name, 1))
	require.NoError(t, RollbackSQLMigration(ctx, name))
	require.NoError(t, db.Exec("CREATE TRIGGER reject_baseline BEFORE INSERT ON versions WHEN NEW.version_id=2 BEGIN SELECT RAISE(ABORT, 'reject baseline'); END;").Error)
	require.ErrorContains(t, BaselineSQLMigrations(ctx, name, 2), "reject baseline")
	countRows(t, db, "versions", 1)
	countRows(t, db, "versions_checksums", 0)
	countRows(t, db, "versions_audit WHERE direction='baseline' AND status='success'", 0)
	countRows(t, db, "versions_audit WHERE direction='baseline' AND status='failed'", 1)
	require.NoError(t, db.Exec("DROP TRIGGER reject_baseline").Error)
	require.NoError(t, BaselineSQLMigrations(ctx, name, 2))
}

func TestMigrationRollbackAfterOutOfOrderBaseline(t *testing.T) {
	name, db, dir := changeDB(t, "migrationAllowOutOfOrder = true")
	ctx := t.Context()
	changeFile(t, dir, 1)
	changeFile(t, dir, 3)
	require.NoError(t, BaselineSQLMigrations(ctx, name, 3))
	changeFile(t, dir, 2)
	require.NoError(t, RunSQLMigrations(ctx, name))
	require.True(t, db.Migrator().HasTable("t2"))
	require.NoError(t, RollbackSQLMigration(ctx, name))
	require.False(t, db.Migrator().HasTable("t2"))
	require.ErrorContains(t, RollbackSQLMigration(ctx, name), "baseline")
	countRows(t, db, "versions_checksums", 2)
}

func TestMigrationDownRejectsInvalidHistory(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	require.NoError(t, RunSQLMigrations(ctx, name))
	require.NoError(t, db.Exec("INSERT INTO versions (version_id, is_applied) VALUES (1, 1)").Error)
	require.ErrorContains(t, DownToSQLMigration(ctx, name, 0), "duplicate")
	require.True(t, db.Migrator().HasTable("t1"))
	require.NoError(t, db.Exec("DELETE FROM versions WHERE id=(SELECT MAX(id) FROM versions)").Error)
	require.NoError(t, db.Exec("UPDATE versions SET id=10 WHERE version_id=0").Error)
	require.ErrorContains(t, DownToSQLMigration(ctx, name, 0), "zero version")
	require.True(t, db.Migrator().HasTable("t1"))
}

func TestMigrationRejectsIgnoredMetadataWrites(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	changeFile(t, dir, 1)
	require.NoError(t, RunSQLMigrations(ctx, name))
	for _, event := range []string{"DELETE ON versions", "DELETE ON versions_checksums", "INSERT ON versions_audit WHEN NEW.status='success'"} {
		require.NoError(t, db.Exec("CREATE TRIGGER skip_write BEFORE "+event+" BEGIN SELECT RAISE(IGNORE); END;").Error)
		require.ErrorContains(t, RollbackSQLMigration(ctx, name), "affected 0 rows")
		require.True(t, db.Migrator().HasTable("t1"))
		countRows(t, db, "versions WHERE version_id=1", 1)
		countRows(t, db, "versions_checksums", 1)
		require.NoError(t, db.Exec("DROP TRIGGER skip_write").Error)
	}
	countRows(t, db, "versions_audit WHERE status='failed'", 3)
	// 历史版本允许没有校验和，此时只需删除原有版本记录。
	require.NoError(t, db.Exec("DELETE FROM versions_checksums").Error)
	require.NoError(t, RollbackSQLMigration(ctx, name))
	require.False(t, db.Migrator().HasTable("t1"))
}
