package worker

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/singleton"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

var testStoreSeq atomic.Int64

// registerTestDB 创建一个独立的 SQLite 文件库并注册到 gorm 单例，返回数据源配置名
func registerTestDB(t *testing.T) string {
	t.Helper()
	path := fmt.Sprintf("%s/jupiter_worker_test_%d_%d.db", t.TempDir(), os.Getpid(), testStoreSeq.Add(1))
	db, err := gorm.Open(sqlite.Open("file:"+path+"?_pragma=busy_timeout(5000)"), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	require.NoError(t, err)
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}

	name := fmt.Sprintf("worker_test_%d", testStoreSeq.Load())
	key := constant.ConfigKey("database." + name)
	singleton.Store(constant.ModuleStoreGorm, key, db)
	return name
}

func TestTaskStoreMigrateAndLogs(t *testing.T) {
	dsnName := registerTestDB(t)

	store, err := newTaskStore(dsnName, "")
	require.NoError(t, err)
	assert.Equal(t, "m_worker_task_logs", store.logTable)
	assert.Equal(t, "m_worker_task_states", store.stateTable)

	ctx := context.Background()
	now := time.Now().Unix()

	require.NoError(t, store.AppendLog(ctx, &TaskLog{Task: "a", Status: TaskStatusSuccess, Trigger: TaskTriggerCron, StartAt: now, EndAt: now, DurationMs: 10, CreateAt: now - 20}))
	require.NoError(t, store.AppendLog(ctx, &TaskLog{Task: "a", Status: TaskStatusFailed, Trigger: TaskTriggerCron, StartAt: now, EndAt: now, DurationMs: 20, Error: "boom", CreateAt: now - 10}))
	require.NoError(t, store.AppendLog(ctx, &TaskLog{Task: "b", Status: TaskStatusSuccess, Trigger: TaskTriggerManual, StartAt: now, EndAt: now, DurationMs: 30, CreateAt: now}))

	// 全量分页（按 ID 倒序）
	logs, total, err := store.QueryLogs(ctx, LogQuery{})
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	require.Len(t, logs, 3)
	assert.Equal(t, "b", logs[0].Task)

	// 按任务名过滤
	logs, total, err = store.QueryLogs(ctx, LogQuery{Task: "a"})
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Len(t, logs, 2)

	// 按状态过滤
	logs, total, err = store.QueryLogs(ctx, LogQuery{Status: TaskStatusFailed})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	require.Len(t, logs, 1)
	assert.Equal(t, "boom", logs[0].Error)

	// 按时间范围过滤
	logs, total, err = store.QueryLogs(ctx, LogQuery{StartAt: now - 10, EndAt: now})
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Len(t, logs, 2)

	// 分页
	logs, total, err = store.QueryLogs(ctx, LogQuery{Page: 2, PageSize: 2})
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	require.Len(t, logs, 1)

	// 无匹配
	logs, total, err = store.QueryLogs(ctx, LogQuery{Task: "none"})
	require.NoError(t, err)
	assert.Equal(t, int64(0), total)
	assert.Empty(t, logs)

	// 清理
	n, err := store.CleanupLogs(ctx, now-15)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
}

func TestTaskStoreStatesAndTablePrefix(t *testing.T) {
	dsnName := registerTestDB(t)

	store, err := newTaskStore(dsnName, "custom_")
	require.NoError(t, err)
	assert.Equal(t, "custom_worker_task_logs", store.logTable)
	assert.Equal(t, "custom_worker_task_states", store.stateTable)

	ctx := context.Background()
	require.NoError(t, store.saveTask(ctx, "a", TaskConfig{Enable: boolPtr(false)}, nil))
	require.NoError(t, store.saveTask(ctx, "b", TaskConfig{}, nil))
	// 再次保存同一任务应更新而非重复插入
	require.NoError(t, store.saveTask(ctx, "a", TaskConfig{Spec: farSpec, Concurrent: true}, nil))

	var states []TaskState
	err = store.db.Table(store.stateTable).Order("task").Find(&states).Error
	require.NoError(t, err)
	require.Len(t, states, 2)
	assert.Equal(t, "a", states[0].Task)
	assert.Equal(t, int8(1), states[0].Enabled)
	require.NotNil(t, states[0].Spec)
	require.NotNil(t, states[0].Concurrent)
	assert.Equal(t, farSpec, *states[0].Spec)
	assert.True(t, *states[0].Concurrent)
	assert.Equal(t, "b", states[1].Task)
}

func TestNewTaskStoreMissingDatasource(t *testing.T) {
	_, err := newTaskStore("not_exists", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not initialized")
}

func TestSanitizeIdentifier(t *testing.T) {
	assert.Equal(t, "m_DROPTABLEx", sanitizeIdentifier("m_; DROP TABLE x"))
	assert.Equal(t, "abc_123", sanitizeIdentifier("abc_123"))
	assert.Equal(t, "", sanitizeIdentifier("中文"))
}

func TestTaskStoreMigrateUpgradesLegacyTable(t *testing.T) {
	dsnName := registerTestDB(t)

	// 模拟旧版本建的表（没有 output 列）
	key := constant.ConfigKey("database." + dsnName)
	val, _ := singleton.Load(constant.ModuleStoreGorm, key)
	db := val.(*gorm.DB)
	require.NoError(t, db.Exec(`CREATE TABLE m_worker_task_logs (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "task" VARCHAR(128) NOT NULL DEFAULT '',
  "status" VARCHAR(16) NOT NULL DEFAULT '',
  "trigger_type" VARCHAR(16) NOT NULL DEFAULT '',
  "start_at" BIGINT NOT NULL DEFAULT 0,
  "end_at" BIGINT NOT NULL DEFAULT 0,
  "duration_ms" BIGINT NOT NULL DEFAULT 0,
  "error" TEXT,
  "create_at" BIGINT NOT NULL DEFAULT 0
)`).Error)

	store, err := newTaskStore(dsnName, "")
	require.NoError(t, err)
	require.True(t, db.Migrator().HasTable(store.instanceTable))
	for _, column := range []string{"output", "run_id", "instance_id", "hostname", "output_truncated", "heartbeat_at", "retry_count", "session_id", "stop_requested", "progress", "retry_of", "retry_of_id"} {
		require.True(t, db.Migrator().HasColumn(store.logTable, column), column)
	}
	for _, column := range []string{"timeout_ns", "distributed", "display_name", "description", "task_group"} {
		require.True(t, db.Migrator().HasColumn(store.stateTable, column), column)
	}
	require.True(t, db.Migrator().HasIndex(store.logTable, store.logTable+"_heartbeat_idx"))
	require.NoError(t, store.migrate())

	ctx := context.Background()
	now := time.Now().Unix()
	require.NoError(t, store.AppendLog(ctx, &TaskLog{Task: "legacy", Status: TaskStatusSuccess, Trigger: TaskTriggerCron, StartAt: now, EndAt: now, Output: "line1\nline2\n", CreateAt: now}))

	logs, total, err := store.QueryLogs(ctx, LogQuery{Task: "legacy"})
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, logs, 1)
	assert.Equal(t, "line1\nline2\n", logs[0].Output)
}

func TestSchedulerSyncsNewAndLegacyTaskRows(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	dsn := registerTestDB(t)
	key := constant.ConfigKey("database." + dsn)
	val, _ := singleton.Load(constant.ModuleStoreGorm, key)
	db := val.(*gorm.DB)
	require.NoError(t, db.Exec(`CREATE TABLE m_worker_task_states (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task VARCHAR(128) NOT NULL UNIQUE,
  enabled INTEGER NOT NULL DEFAULT 0,
  update_at BIGINT NOT NULL DEFAULT 0
)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO m_worker_task_states(task, enabled, update_at) VALUES ('legacy', 0, 42)`).Error)
	run := func(context.Context) error { return nil }
	RegisterResident(&testCommand{name: "legacy", fn: run}, farSpec)
	RegisterResident(&testCommand{name: "new", fn: run}, farSpec)
	RegisterFunc("fromTOML", run)
	RegisterFunc("manual", run)
	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: dsn, Tasks: map[string]TaskConfig{
		"legacy":   {Concurrent: true},
		"fromTOML": {Spec: farSpec, Enable: boolPtr(false)},
		"missing":  {Spec: farSpec},
	}})
	assert.Contains(t, s.entries, "new")
	assert.NotContains(t, s.entries, "legacy")
	assert.NotContains(t, s.entries, "fromTOML")

	var states []TaskState
	require.NoError(t, db.Table(s.getStore().stateTable).Order("task").Find(&states).Error)
	require.Len(t, states, 3)
	for _, state := range states {
		require.NotNil(t, state.Spec)
		assert.Equal(t, farSpec, *state.Spec)
		require.NotNil(t, state.Concurrent)
		require.NotNil(t, state.Distributed)
	}
	assert.Equal(t, "fromTOML", states[0].Task)
	assert.Zero(t, states[0].Enabled)
	assert.Equal(t, "legacy", states[1].Task)
	assert.Zero(t, states[1].Enabled)
	assert.True(t, *states[1].Concurrent)
	assert.Equal(t, int64(42), states[1].UpdateAt)
	assert.Equal(t, "new", states[2].Task)
	assert.Equal(t, int8(1), states[2].Enabled)
	assert.False(t, *states[2].Concurrent)
}

func TestSchedulerRemovesUnregisteredTaskStatesAndKeepsLogs(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	ctx := context.Background()
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t), Tasks: map[string]TaskConfig{
		"removed": {Spec: farSpec},
	}}
	run := func(context.Context) error { return nil }
	RegisterFunc("removed", run)
	RegisterResident(&testCommand{name: "kept", fn: run}, farSpec)

	s := startScheduler(t, cfg)
	s.runTask("removed", TaskTriggerManual, nil)
	require.NoError(t, s.SetEnabled("kept", false))
	s.Stop()

	resetRegistry(t)
	RegisterResident(&testCommand{name: "kept", fn: run}, farSpec)
	restarted := startScheduler(t, cfg)
	_, err := restarted.getStore().loadTask(ctx, "removed")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	state, err := restarted.getStore().loadTask(ctx, "kept")
	require.NoError(t, err)
	assert.Zero(t, state.Enabled)
	restarted.Stop()

	resetRegistry(t)
	empty := startScheduler(t, cfg)
	var count int64
	require.NoError(t, empty.getStore().db.Table(empty.getStore().stateTable).Count(&count).Error)
	assert.Zero(t, count)
	logs, _, err := empty.Logs(ctx, LogQuery{Task: "removed"})
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, TaskStatusSuccess, logs[0].Status)
}

func TestTaskOutputAddsNewlinePerWrite(t *testing.T) {
	// 不在任务上下文中时返回 io.Discard，写入不报错
	assert.Equal(t, io.Discard, Output(context.Background()))

	ctx, output := withOutput(context.Background())
	w := Output(ctx)
	n, err := w.Write([]byte("第一行"))
	require.NoError(t, err)
	assert.Equal(t, len("第一行"), n)
	_, err = w.Write([]byte("第二行\n"))
	require.NoError(t, err)
	_, err = w.Write([]byte("第三行"))
	require.NoError(t, err)
	// 空写入不产生空行
	_, err = w.Write(nil)
	require.NoError(t, err)

	assert.Equal(t, "第一行\n第二行\n第三行\n", output.String())

	// Writeln 语义同 fmt.Fprintln：参数间加空格、末尾换行
	ctx2, output2 := withOutput(context.Background())
	Writeln(ctx2, "页：0", "条数：30/30")
	Writeln(ctx2, "执行时间", 6.8)
	Writeln(ctx2)
	assert.Equal(t, "页：0 条数：30/30\n执行时间 6.8\n\n", output2.String())

	// 不在任务上下文中时静默丢弃，不 panic
	Writeln(context.Background(), "ignored")
}
