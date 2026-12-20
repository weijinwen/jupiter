package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/singleton"
	"gorm.io/gorm"
)

// withDefaultScheduler 将测试调度器设为全局默认，测试结束后恢复
func withDefaultScheduler(t *testing.T, s *Scheduler) {
	t.Helper()
	restore := setDefaultScheduler(s)
	t.Cleanup(restore)
}

// decodeResponse 解析管理端点响应
func decodeResponse(t *testing.T, rec *httptest.ResponseRecorder) (map[string]any, int) {
	t.Helper()
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	code, _ := body["code"].(float64)
	return body, int(code)
}

func TestGovernorTasksEndpoint(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	RegisterResident(&testCommand{name: "ep", fn: func(ctx context.Context) error { return nil }}, "@every 10s")
	s := startScheduler(t, &SchedulerConfig{Enable: true})
	withDefaultScheduler(t, s)

	rec := httptest.NewRecorder()
	handleTasks(rec, httptest.NewRequest(http.MethodGet, "/worker/tasks", nil))
	assert.Equal(t, http.StatusOK, rec.Code)

	body, code := decodeResponse(t, rec)
	assert.Equal(t, 0, code)
	list, ok := body["data"].([]any)
	require.True(t, ok)
	require.Len(t, list, 1)
	item := list[0].(map[string]any)
	assert.Equal(t, "ep", item["name"])
	assert.Equal(t, TaskTypeResident, item["type"])
	assert.Equal(t, true, item["enabled"])

	// 方法不允许
	rec = httptest.NewRecorder()
	handleTasks(rec, httptest.NewRequest(http.MethodPost, "/worker/tasks", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestGovernorEnableEndpoint(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	dsnName := registerTestDB(t)

	RegisterResident(&testCommand{name: "toggle", fn: func(ctx context.Context) error { return nil }}, "@every 10s")
	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: dsnName})
	withDefaultScheduler(t, s)

	// 关闭
	body := bytes.NewBufferString(`{"task":"toggle","enabled":false}`)
	rec := httptest.NewRecorder()
	handleTaskEnable(rec, httptest.NewRequest(http.MethodPost, "/worker/tasks/enable", body))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, s.entries, "toggle")

	// 再开启
	body = bytes.NewBufferString(`{"task":"toggle","enabled":true}`)
	rec = httptest.NewRecorder()
	handleTaskEnable(rec, httptest.NewRequest(http.MethodPost, "/worker/tasks/enable", body))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, s.entries, "toggle")

	// 参数缺失
	rec = httptest.NewRecorder()
	handleTaskEnable(rec, httptest.NewRequest(http.MethodPost, "/worker/tasks/enable", bytes.NewBufferString(`{}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 不可调度的任务
	rec = httptest.NewRecorder()
	handleTaskEnable(rec, httptest.NewRequest(http.MethodPost, "/worker/tasks/enable", bytes.NewBufferString(`{"task":"missing","enabled":true}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestGovernorUpdateTaskPersistsScheduleAndAppliesImmediately(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t)}
	var calls atomic.Int32
	RegisterResident(&testCommand{name: "editable", fn: func(context.Context) error {
		calls.Add(1)
		return nil
	}}, farSpec)
	s := startScheduler(t, cfg)
	withDefaultScheduler(t, s)
	mux := http.NewServeMux()
	RegisterGovernorHandlers(func(route string, handler http.HandlerFunc) { mux.Handle(route, handler) })
	post := func(body string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/worker/tasks/update", bytes.NewBufferString(body)))
		return rec.Code
	}

	before := s.entries["editable"]
	require.Equal(t, http.StatusOK, post(`{"task":"editable","spec":"30 0 1 1 *","concurrent":true}`))
	after := s.entries["editable"]
	require.NotSame(t, before, after)
	require.False(t, s.cron.Entry(before.id).Valid())
	next := s.cron.Entry(after.id).Next
	require.False(t, next.IsZero())
	assert.Equal(t, 30, next.Minute())
	s.runTask("editable", TaskTriggerCron, before)
	assert.Zero(t, calls.Load())

	require.Equal(t, http.StatusBadRequest, post(`{"task":"editable","spec":"CRON_TZ=UTC","enabled":false}`))
	require.Equal(t, http.StatusBadRequest, post(`{"task":"editable"}`))
	assert.Same(t, after, s.entries["editable"])

	db := s.getStore().db
	callbacks := db.Callback().Create()
	require.NoError(t, callbacks.Before("gorm:create").Register("test_worker_save_failed", func(tx *gorm.DB) {
		_ = tx.AddError(errors.New("write failed"))
	}))
	assert.Equal(t, http.StatusInternalServerError, post(`{"task":"editable","enabled":false}`))
	require.NoError(t, callbacks.Remove("test_worker_save_failed"))
	assert.Same(t, after, s.entries["editable"])
	assert.True(t, s.Tasks()[0].Enabled)

	require.Equal(t, http.StatusOK, post(`{"task":"editable","enabled":false}`))
	assert.NotContains(t, s.entries, "editable")
	state, err := s.getStore().loadTask(context.Background(), "editable")
	require.NoError(t, err)
	require.NotNil(t, state.Spec)
	require.NotNil(t, state.Concurrent)
	assert.Equal(t, "30 0 1 1 *", *state.Spec)
	assert.True(t, *state.Concurrent)
	assert.Zero(t, state.Enabled)

	s.Stop()
	restarted := startScheduler(t, cfg)
	info := restarted.Tasks()[0]
	assert.Equal(t, "30 0 1 1 *", info.Spec)
	assert.True(t, info.Concurrent)
	assert.False(t, info.Enabled)
	assert.NotContains(t, restarted.entries, "editable")
	require.NoError(t, restarted.SetEnabled("editable", true))
	assert.Contains(t, restarted.entries, "editable")
}

func TestGovernorRunEndpoint(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	var calls int32
	RegisterManual(&testCommand{name: "manual", fn: func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}})
	s := startScheduler(t, &SchedulerConfig{Enable: true})
	withDefaultScheduler(t, s)

	rec := httptest.NewRecorder()
	handleTaskRun(rec, httptest.NewRequest(http.MethodPost, "/worker/tasks/run", bytes.NewBufferString(`{"task":"manual"}`)))
	assert.Equal(t, http.StatusOK, rec.Code)
	waitFor(t, time.Second, func() bool { return atomic.LoadInt32(&calls) == 1 }, "manual task should run")

	// 未注册任务
	rec = httptest.NewRecorder()
	handleTaskRun(rec, httptest.NewRequest(http.MethodPost, "/worker/tasks/run", bytes.NewBufferString(`{"task":"missing"}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 缺少 task
	rec = httptest.NewRecorder()
	handleTaskRun(rec, httptest.NewRequest(http.MethodPost, "/worker/tasks/run", bytes.NewBufferString(`{}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestGovernorLogsEndpoint(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	dsnName := registerTestDB(t)

	RegisterResident(&testCommand{name: "logged", fn: func(ctx context.Context) error { return nil }}, "@every 10s")
	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: dsnName})
	withDefaultScheduler(t, s)

	s.runTask("logged", TaskTriggerManual, nil)

	rec := httptest.NewRecorder()
	handleLogs(rec, httptest.NewRequest(http.MethodGet, "/worker/logs?task=logged&page=1&pageSize=10", nil))
	assert.Equal(t, http.StatusOK, rec.Code)

	body, code := decodeResponse(t, rec)
	assert.Equal(t, 0, code)
	data := body["data"].(map[string]any)
	assert.Equal(t, float64(1), data["total"])
	list := data["list"].([]any)
	require.Len(t, list, 1)
	assert.Equal(t, TaskStatusSuccess, list[0].(map[string]any)["status"])
}

func TestGovernorEndpointsWithoutScheduler(t *testing.T) {
	withDefaultScheduler(t, nil)

	rec := httptest.NewRecorder()
	handleTasks(rec, httptest.NewRequest(http.MethodGet, "/worker/tasks", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	rec = httptest.NewRecorder()
	handleLogs(rec, httptest.NewRequest(http.MethodGet, "/worker/logs", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestGovernorEndpointsWithDisabledScheduler(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	dsnName := registerTestDB(t)

	RegisterResident(&testCommand{name: "disabled", fn: func(context.Context) error { return nil }}, "@every 10s")
	s := startScheduler(t, &SchedulerConfig{Store: dsnName})
	withDefaultScheduler(t, s)

	rec := httptest.NewRecorder()
	handleLogs(rec, httptest.NewRequest(http.MethodGet, "/worker/logs", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	rec = httptest.NewRecorder()
	body := bytes.NewBufferString(`{"task":"disabled","enabled":false}`)
	handleTaskEnable(rec, httptest.NewRequest(http.MethodPost, "/worker/tasks/enable", body))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	value, ok := singleton.Load(constant.ModuleStoreGorm, constant.ConfigKey("database."+dsnName))
	require.True(t, ok)
	db := value.(*gorm.DB)
	assert.False(t, db.Migrator().HasTable("m_worker_task_logs"))
	assert.False(t, db.Migrator().HasTable("m_worker_task_states"))
}
