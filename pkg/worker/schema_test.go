package worker

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWorkerSchemaModes(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	name := registerTestDB(t)
	cfg := &SchedulerConfig{Enable: true, Store: name, TablePrefix: "ops_", SchemaMode: "validate"}
	require.Equal(t, "auto", DefaultSchedulerConfig().SchemaMode)
	store, err := openTaskStore(name, "ops_", "manual")
	require.NoError(t, err)
	require.ErrorContains(t, NewScheduler(cfg).Start(), "ops_worker_task_logs")
	cfg.SchemaMode = "manual"
	require.Error(t, NewScheduler(cfg).Start())
	require.False(t, store.db.Migrator().HasTable(store.logTable))
	require.False(t, store.db.Migrator().HasTable(store.stateTable))
	require.NoError(t, MigrateTaskStore(name, "ops_"))
	require.NoError(t, MigrateTaskStore(name, "ops_"))
	for _, mode := range []string{"validate", "manual", "auto", ""} {
		cfg.SchemaMode = mode
		s := NewScheduler(cfg)
		require.NoError(t, s.Start(), mode)
		require.NotNil(t, s.getStore())
		s.Stop()
	}
	require.False(t, store.db.Migrator().HasTable("m_worker_task_logs"))
	require.NoError(t, store.db.Exec("ALTER TABLE ops_worker_task_states DROP COLUMN timeout_ns").Error)
	cfg.SchemaMode = "validate"
	require.ErrorContains(t, NewScheduler(cfg).Start(), "timeout_ns")
	require.False(t, store.db.Migrator().HasColumn(store.stateTable, "timeout_ns"))
	_, err = openTaskStore(name, "ops_", "manual")
	require.NoError(t, err)
	require.False(t, store.db.Migrator().HasColumn(store.stateTable, "timeout_ns"))
	require.NoError(t, MigrateTaskStore(name, "ops_"))
	require.NoError(t, store.validateSchema())
	require.NoError(t, store.db.Exec("DROP TABLE ops_worker_task_leases").Error)
	require.NoError(t, store.db.Exec("CREATE TABLE ops_worker_task_leases(task TEXT,owner_id TEXT,expires_at INTEGER,last_slot INTEGER,last_start INTEGER,UNIQUE(task,owner_id))").Error)
	require.ErrorContains(t, store.validateSchema(), "missing unique key")
	require.NoError(t, store.db.Exec("CREATE UNIQUE INDEX custom_task ON ops_worker_task_leases(task)").Error)
	require.NoError(t, store.validateSchema())
}

func TestWorkerSchemaInvalidAndUpdateBeforeStart(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	RegisterResident(&testCommand{name: "job"}, farSpec)
	cfg := &SchedulerConfig{Enable: true, SchemaMode: "typo", StoreFailurePolicy: "memory"}
	require.ErrorContains(t, NewScheduler(cfg).Start(), "invalid schemaMode")
	cfg.Store = registerTestDB(t)
	require.ErrorContains(t, NewScheduler(cfg).SetEnabled("job", true), "invalid schemaMode")
	cfg.SchemaMode = "validate"
	cfg.StoreFailurePolicy = "stop"
	s := NewScheduler(cfg)
	require.ErrorContains(t, s.SetEnabled("job", true), "worker_task_logs")
	require.NoError(t, MigrateTaskStore(cfg.Store, ""))
	require.NoError(t, s.Start())
	s.Stop()
}
