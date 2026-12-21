package gorm

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
	"github.com/weijinwen/jupiter/pkg/worker"
)

func TestSQLMigrationValidateOffline(t *testing.T) {
	resetSQLMigrationRegistry(t)
	dir := t.TempDir()
	loadMigrationTestConfigWithExtra(t, "offline", "", fmt.Sprintf("migrationDir = %q", dir))
	path := filepath.Join(dir, "1_init.sql")
	writeSQLMigration(t, dir, "1_init.sql", "-- +goose Up\n")
	require.ErrorContains(t, ValidateSQLMigrations(t.Context()), "empty")
	require.NoError(t, os.WriteFile(path, []byte("-- +goose Up\nSELECT 1;\n"), 0600))
	require.NoError(t, ValidateSQLMigrations(t.Context(), "offline"))
	require.Error(t, ValidateSQLMigrations(t.Context(), "missing"))
	require.Equal(t, []string{"offline"}, migrationFilterArgs("migration:plan", []string{"offline"}))
	require.Equal(t, []string{"offline"}, migrationFilterArgs("run", []string{"migration:validate", "offline"}))
}

func TestSQLMigrationValidateFiles(t *testing.T) {
	for _, tc := range []struct{ name, data, want string }{
		{"bad.sql", "-- +goose Up\nSELECT 1;", "filename"},
		{"1_init.go", "package migrations", "unsupported Go migration"},
		{"1_bad.sql", "SELECT 1;", "before"},
		{"2_bad.sql", "-- +goose Up\nSELECT 1", "semicolon"},
		{"2_bad.sql", "-- +goose Up\nSELECT 1;-- done\n", "semicolon"},
		{"2_bad.sql", "-- +goose Up\nSELECT 1; /* done */\n", "semicolon"},
		{"2_bad.sql", "-- +goose Up\nSELECT 1; # done\n", "semicolon"},
		{"2_bad.sql", "/* file header */\n-- +goose Up\nSELECT 1;\n", "before"},
		{"2_bad.sql", "# file header\n-- +goose Up\nSELECT 1;\n", "before"},
		{"2_bad.sql", "-- +goose Up\n-- +goose StatementBegin\nSELECT 1;", "StatementEnd"},
		{"2_bad.sql", "-- +goose Up\nSELECT 1;\n-- +goose Up", "duplicate Up"},
	} {
		_, err := scanMigrationFiles(t.Context(), fstest.MapFS{tc.name: {Data: []byte(tc.data)}})
		require.ErrorContains(t, err, tc.want)
	}
	resetSQLMigrationRegistry(t)
	files := fstest.MapFS{"1_a.sql": {Data: []byte("-- +goose Up\nSELECT 1;\n")}}
	require.NoError(t, AddSQLMigrations("embedded", files))
	require.NoError(t, ValidateSQLMigrations(t.Context(), "embedded"))
	files["01_dup.sql"] = files["1_a.sql"]
	require.ErrorContains(t, ValidateSQLMigrations(t.Context()), "duplicate version")

}

func TestSQLMigrationPlanChecksumsAndHistory(t *testing.T) {
	resetSQLMigrationRegistry(t)
	dir := t.TempDir()
	loadMigrationTestConfigWithExtra(t, "plan", "file:plan?mode=memory&cache=shared", fmt.Sprintf("migrationDir = %q\nmigrationTable = \"plan_history\"", dir))
	db := StdConfig("plan").MustSingleton()
	t.Cleanup(func() { closeTestDB(t, db) })
	first := "-- +goose Up\nCREATE TABLE items(id INTEGER);\n"
	writeSQLMigration(t, dir, "2_init.sql", first)
	var buf bytes.Buffer
	ctx := t.Context()
	require.NoError(t, WriteSQLMigrationPlan(ctx, &buf))
	require.Contains(t, buf.String(), "[pending] 2_init.sql")
	for _, table := range []string{"plan_history", "plan_history_checksums", "items"} {
		require.False(t, db.Migrator().HasTable(table))
	}
	require.NoError(t, RunSQLMigrations(ctx))
	buf.Reset()
	require.NoError(t, WriteSQLMigrationPlan(ctx, &buf))
	require.Contains(t, buf.String(), "[applied] 2_init.sql")
	writeSQLMigration(t, dir, "3_add.sql", "-- +goose Up\nCREATE TABLE more(id INTEGER);\n")
	writeSQLMigration(t, dir, "2_init.sql", first+"-- edited\n")
	require.ErrorContains(t, WriteSQLMigrationPlan(ctx, io.Discard), "checksum mismatch")
	require.ErrorContains(t, RunSQLMigrations(ctx), "checksum mismatch")
	require.False(t, db.Migrator().HasTable("more"))
	require.NoError(t, os.Remove(filepath.Join(dir, "2_init.sql")))
	require.ErrorContains(t, WriteSQLMigrationPlan(ctx, io.Discard), "missing migration")
	writeSQLMigration(t, dir, "2_init.sql", first)
	require.NoError(t, db.Exec("DELETE FROM plan_history_checksums").Error)
	buf.Reset()
	require.NoError(t, WriteSQLMigrationPlan(ctx, &buf))
	require.Contains(t, buf.String(), "[unverified] 2_init.sql")
	writeSQLMigration(t, dir, "1_old.sql", "-- +goose Up\nSELECT 1;\n")
	require.ErrorContains(t, WriteSQLMigrationPlan(ctx, io.Discard), "out-of-order")
}

func TestSQLMigrationPreflightAllBeforeFirstWrite(t *testing.T) {
	resetSQLMigrationRegistry(t)
	first, second := t.TempDir(), t.TempDir()
	loadRawMigrationTestConfig(t, fmt.Sprintf(`
[jupiter.database.check_a]
dsn = "file:preflight_a?mode=memory&cache=shared"
migrationDir = %q
[jupiter.database.check_b]
dsn = "file:preflight_b?mode=memory&cache=shared"
migrationDir = %q
`, first, second))
	db := StdConfig("check_a").MustSingleton()
	t.Cleanup(func() { closeTestDB(t, db) })
	writeSQLMigration(t, first, "1_first.sql", "-- +goose Up\nCREATE TABLE should_not_exist(id INTEGER);")
	writeSQLMigration(t, second, "1_bad.sql", "-- +goose Up\nSELECT 2; /* comment after semicolon */")
	require.ErrorContains(t, RunSQLMigrations(t.Context()), "check_b")
	require.False(t, db.Migrator().HasTable("should_not_exist"))
	require.False(t, db.Migrator().HasTable("goose_db_version_checksums"))
}

func TestSQLMigrationMissingAfterPreflight(t *testing.T) {
	resetSQLMigrationRegistry(t)
	dir := t.TempDir()
	loadMigrationTestConfigWithExtra(t, "lost_file", "file:lost_file?mode=memory&cache=shared", fmt.Sprintf("migrationDir = %q", dir))
	db := StdConfig("lost_file").MustSingleton()
	t.Cleanup(func() { closeTestDB(t, db) })
	writeSQLMigration(t, dir, "1_init.sql", "-- +goose Up\nCREATE TABLE must_not_run (id INTEGER);\n")
	writeSQLMigration(t, dir, "2_add.sql", "-- +goose Up\nSELECT 2;\n")
	target, err := planTarget(t.Context(), "lost_file", io.Discard)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(dir, "2_add.sql")))
	require.ErrorContains(t, runSQLMigrationDatabase(t.Context(), target), "changed after preflight")
	require.False(t, db.Migrator().HasTable("must_not_run"))
	require.False(t, db.Migrator().HasTable("goose_db_version_checksums"))
}

func TestSQLMigrationNonTransactionalHistoryFailure(t *testing.T) {
	resetSQLMigrationRegistry(t)
	dir := t.TempDir()
	loadMigrationTestConfigWithExtra(t, "metadata", "file:metadata?mode=memory&cache=shared", fmt.Sprintf("migrationDir = %q", dir))
	db := StdConfig("metadata").MustSingleton()
	t.Cleanup(func() { closeTestDB(t, db) })
	writeSQLMigration(t, dir, "1_init.sql", "-- +goose Up\nSELECT 1;\n")
	require.NoError(t, RunSQLMigrations(t.Context()))
	require.NoError(t, db.Exec(`CREATE TRIGGER reject_version BEFORE INSERT ON goose_db_version
		WHEN NEW.version_id = 2 BEGIN SELECT RAISE(ABORT, 'history unavailable'); END;`).Error)
	writeSQLMigration(t, dir, "2_tweak.sql", "-- +goose NO TRANSACTION\n-- +goose Up\nSELECT 2;\n")
	require.ErrorContains(t, RunSQLMigrations(t.Context()), "history unavailable")
	var buf bytes.Buffer
	require.NoError(t, WriteSQLMigrationPlan(t.Context(), &buf))
	require.Contains(t, buf.String(), "[pending] 2_tweak.sql")
	require.Contains(t, buf.String(), "dirty migration")
	require.ErrorContains(t, RunSQLMigrations(t.Context()), "dirty migration")
	countRows(t, db, "goose_db_version_checksums", 1)
	countRows(t, db, "goose_db_version_dirty WHERE version_id=2", 1)
}

func TestSQLMigrationPlanRejectsEmptyHistory(t *testing.T) {
	resetSQLMigrationRegistry(t)
	dir := t.TempDir()
	loadMigrationTestConfigWithExtra(t, "empty_history", "file:empty_history?mode=memory&cache=shared", fmt.Sprintf("migrationDir = %q", dir))
	db := StdConfig("empty_history").MustSingleton()
	t.Cleanup(func() { closeTestDB(t, db) })
	writeSQLMigration(t, dir, "1_init.sql", "-- +goose Up\nSELECT 1;\n")
	require.NoError(t, db.Exec("CREATE TABLE goose_db_version(id INTEGER, version_id INTEGER, is_applied INTEGER, tstamp TIMESTAMP)").Error)
	require.ErrorContains(t, WriteSQLMigrationPlan(t.Context(), io.Discard), "missing zero version")
	require.False(t, db.Migrator().HasTable("goose_db_version_checksums"))
}

func TestSQLMigrationRestrictedToCLI(t *testing.T) {
	commands := []string{"migration:lint", "migration:run", "migration:status", "migration:validate", "migration:plan"}
	var registered []string
	for _, name := range worker.List() {
		if strings.HasPrefix(name, "migration:") {
			registered = append(registered, name)
		}
	}
	require.ElementsMatch(t, commands, registered)
	for _, name := range commands {
		args := []string{"db"}
		require.Equal(t, args, migrationFilterArgs(name, args))
		require.Equal(t, args, migrationFilterArgs("run", []string{name, "db"}))
		s := worker.NewScheduler(&worker.SchedulerConfig{Enable: true, Tasks: map[string]worker.TaskConfig{name: {Spec: "0 0 1 1 *"}}})
		require.NoError(t, s.Start())
		require.ErrorContains(t, s.RunOnce(name), "restricted")
		require.Error(t, s.SetEnabled(name, true))
		s.Stop()
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, worker.Execute(ctx, "migration:run"), context.Canceled)
	require.ErrorIs(t, worker.Execute(ctx, "migration:lint"), context.Canceled)
}
