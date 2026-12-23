package worker

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/singleton"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestWorkerPostgresSchema(t *testing.T) {
	db, err := gorm.Open(postgres.Open("host=localhost dbname=unused"), &gorm.Config{
		DisableAutomaticPing: true,
		DryRun:               true,
	})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	const name = "worker_postgres_schema_test"
	singleton.Store(constant.ModuleStoreGorm, constant.ConfigKey("database."+name), db)

	cfg := &SchedulerConfig{Store: name, Schema: "ops", SchemaMode: "manual"}
	store, err := NewScheduler(cfg).initStore()
	require.NoError(t, err)
	for _, table := range []string{store.logTable, store.stateTable, store.leaseTable, store.instanceTable, store.changeTable} {
		require.Contains(t, table, "ops.m_worker_")
		require.Contains(t, store.quote(table), `"ops"."m_worker_`)
	}
	var logs []TaskLog
	query := db.Table(store.logTable).Find(&logs)
	require.NoError(t, query.Error)
	require.Contains(t, query.Statement.SQL.String(), `FROM "ops"."m_worker_task_logs"`)
	require.Equal(t, "m_worker_task_logs_heartbeat_idx", workerIndexName(store.logTable, "_heartbeat_idx"))

	_, err = openTaskStore(name, "", "manual", "ops.other")
	require.ErrorContains(t, err, "invalid worker schema")
	_, err = openTaskStore(registerTestDB(t), "", "manual", "ops")
	require.ErrorContains(t, err, "requires a PostgreSQL datasource")
}

func TestWorkerSchemaModes(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	name := registerTestDB(t)
	cfg := &SchedulerConfig{Enable: true, Store: name, TablePrefix: "ops_", SchemaMode: "validate"}
	require.Equal(t, "auto", DefaultSchedulerConfig().SchemaMode)
	store, err := openTaskStore(name, "ops_", "manual", "")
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
	_, err = openTaskStore(name, "ops_", "manual", "")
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
