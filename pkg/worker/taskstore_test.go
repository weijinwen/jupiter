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
	require.NoError(t, store.SaveState(ctx, "a", false))
	require.NoError(t, store.SaveState(ctx, "b", true))
	// 再次保存同一任务应更新而非重复插入
	require.NoError(t, store.SaveState(ctx, "a", true))

	states, err := store.LoadStates(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"a": true, "b": true}, states)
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

func TestTaskStoreMigrateAddsOutputColumnToLegacyTable(t *testing.T) {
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

	ctx := context.Background()
	now := time.Now().Unix()
	require.NoError(t, store.AppendLog(ctx, &TaskLog{Task: "legacy", Status: TaskStatusSuccess, Trigger: TaskTriggerCron, StartAt: now, EndAt: now, Output: "line1\nline2\n", CreateAt: now}))

	logs, total, err := store.QueryLogs(ctx, LogQuery{Task: "legacy"})
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, logs, 1)
	assert.Equal(t, "line1\nline2\n", logs[0].Output)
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
