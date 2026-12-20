package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/weijinwen/jupiter/pkg/conf"
)

func TestResidentMetadataRetryConfig(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	conf.Reset()
	t.Cleanup(conf.Reset)
	RegisterResident(&testCommand{name: "sync", fn: func(context.Context) error { return nil }}, farSpec,
		WithDisplayName("数据同步"), WithDescription("同步短剧数据"), WithGroup("默认组"))
	require.NoError(t, conf.LoadFromReader(bytes.NewBufferString(`
[jupiter.cron.worker]
enable = true
maxConcurrency = 4
[jupiter.cron.worker.tasks.sync]
group = "采集"
retry = 3
retryInterval = "2s"
retryBackoff = 1.5
retryMaxInterval = "4s"
`), toml.Unmarshal))
	cfg := SchedulerConfigFromConf()
	require.Equal(t, 4, cfg.MaxConcurrency)
	s := startScheduler(t, cfg)
	task := s.Tasks()[0]
	require.Equal(t, "数据同步", task.DisplayName)
	require.Equal(t, "同步短剧数据", task.Description)
	require.Equal(t, "采集", task.Group)
	require.Equal(t, 3, task.Retry)
	require.Equal(t, "2s", task.RetryInterval)
	require.Equal(t, 1.5, task.RetryBackoff)
	require.Equal(t, "4s", task.RetryMaxInterval)
	policy := s.settings["sync"]
	require.Equal(t, 3*time.Second, policy.nextDelay(2*time.Second))
	require.Equal(t, 4*time.Second, policy.nextDelay(3*time.Second))
	for _, bad := range []TaskConfig{{Retry: -1}, {RetryBackoff: 0.5}, {RetryInterval: -1}, {RetryInterval: time.Minute, RetryMaxInterval: time.Second}} {
		require.Error(t, NewScheduler(&SchedulerConfig{Enable: true, Tasks: map[string]TaskConfig{"sync": bad}}).Start())
	}
	require.Error(t, NewScheduler(&SchedulerConfig{Enable: true, MaxConcurrency: -1}).Start())
}

func TestRetryKeepsIdentityAndAlertsOnce(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	ctx := t.Context()
	var attempts int
	var fail bool
	var logID uint64
	var s *Scheduler
	RegisterFunc("sync", func(c context.Context) error {
		rows, total, err := s.Logs(ctx, LogQuery{Task: "sync", Status: TaskStatusRunning})
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		if attempts == 0 {
			logID = rows[0].ID
		}
		require.Equal(t, logID, rows[0].ID)
		require.Equal(t, attempts, rows[0].RetryCount)
		require.Equal(t, attempts, s.Tasks()[0].LastRun.RetryCount)
		require.Positive(t, rows[0].HeartbeatAt)
		require.Zero(t, rows[0].EndAt)
		attempts++
		Writeln(c, "attempt", attempts)
		if attempts < 3 || fail {
			return errors.New("sync failed")
		}
		return nil
	})
	s = startScheduler(t, &SchedulerConfig{Enable: true, Store: registerTestDB(t), Tasks: map[string]TaskConfig{
		"sync": {Spec: farSpec, Distributed: true, Retry: 2, RetryInterval: time.Millisecond},
	}})
	var alerts []TaskLog
	s.SetFailureHandler(func(c context.Context, log TaskLog) {
		_, ok := c.Deadline()
		assert.True(t, ok)
		alerts = append(alerts, log)
		panic("notification error")
	})
	s.runTask("sync", TaskTriggerManual, nil)
	require.Empty(t, alerts)
	require.Equal(t, 3, attempts)
	last := s.Tasks()[0].LastRun
	require.Equal(t, logID, last.ID)
	require.Equal(t, TaskStatusSuccess, last.Status)
	require.Equal(t, 2, last.RetryCount)
	require.Contains(t, last.Output, "attempt 3")
	attempts, fail = 0, true
	s.runTask("sync", TaskTriggerManual, nil)
	require.Equal(t, 3, attempts)
	require.Len(t, alerts, 1)
	require.Equal(t, logID, alerts[0].ID)
	require.Equal(t, TaskStatusFailed, alerts[0].Status)
	require.Equal(t, 2, alerts[0].RetryCount)
	stats, err := s.Stats(ctx, "sync", 0, 0)
	require.NoError(t, err)
	require.Len(t, stats, 1)
	require.EqualValues(t, 2, stats[0].Total)
	require.EqualValues(t, 4, stats[0].Retries)
	require.EqualValues(t, 50, stats[0].SuccessRate)
	rows, total, err := s.Logs(ctx, LogQuery{Task: "sync"})
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Equal(t, alerts[0].RunID, rows[0].RunID)
}

func TestRetryWriteFailureDoesNotCountUnstartedAttempt(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	calls := 0
	RegisterFunc("sync", func(context.Context) error {
		calls++
		return errors.New("failed")
	})
	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: registerTestDB(t), Tasks: map[string]TaskConfig{
		"sync": {Spec: farSpec, Retry: 1, RetryInterval: time.Millisecond},
	}})
	store := s.getStore()
	require.NoError(t, store.db.Exec("CREATE TRIGGER reject_retry BEFORE UPDATE ON "+store.quote(store.logTable)+
		" WHEN NEW.status = 'running' AND NEW.retry_count > OLD.retry_count BEGIN SELECT RAISE(ABORT, 'cannot update retry'); END").Error)
	s.runTask("sync", TaskTriggerManual, nil)
	require.Equal(t, 1, calls)
	last := s.Tasks()[0].LastRun
	require.Equal(t, TaskStatusFailed, last.Status)
	require.Zero(t, last.RetryCount)
	stats, err := s.Stats(t.Context(), "sync", 0, 0)
	require.NoError(t, err)
	require.Len(t, stats, 1)
	require.Zero(t, stats[0].Retries)
}

func TestFinishLogKeepsStatusWhenOutputRejected(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	RegisterResident(&testCommand{name: "sync", fn: func(ctx context.Context) error {
		Writeln(ctx, "test output")
		return nil
	}}, farSpec)
	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: registerTestDB(t)})
	store := s.getStore()
	require.NoError(t, store.db.Exec("CREATE TRIGGER reject_output BEFORE UPDATE ON "+store.quote(store.logTable)+
		" WHEN NEW.output <> '' BEGIN SELECT RAISE(ABORT, 'output too large'); END").Error)
	s.runTask("sync", TaskTriggerManual, nil)
	rows, _, err := s.Logs(t.Context(), LogQuery{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, TaskStatusSuccess, rows[0].Status)
	require.True(t, rows[0].OutputTruncated)
	require.Zero(t, rows[0].HeartbeatAt)
	require.Equal(t, rows[0].ID, s.Tasks()[0].LastRun.ID)
}

func TestRetryCancellationAndGlobalLimit(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	var attempts, other, alerts atomic.Int32
	RegisterFunc("slow", func(ctx context.Context) error { attempts.Add(1); return errors.New("retry") })
	RegisterFunc("other", func(ctx context.Context) error { other.Add(1); return nil })
	s := startScheduler(t, &SchedulerConfig{Enable: true, MaxConcurrency: 1, Tasks: map[string]TaskConfig{
		"slow":  {Spec: farSpec, Retry: 2, RetryInterval: time.Hour},
		"other": {Spec: farSpec, Concurrent: true},
	}})
	s.SetFailureHandler(func(context.Context, TaskLog) { alerts.Add(1) })
	id, err := s.RunOnceID("slow")
	require.NoError(t, err)
	waitFor(t, time.Second, func() bool { return attempts.Load() == 1 }, "missing first attempt")
	s.runTask("other", TaskTriggerManual, nil)
	require.Zero(t, other.Load())
	require.Equal(t, TaskStatusSkipped, s.Tasks()[0].LastRun.Status)
	require.Contains(t, s.Tasks()[0].LastRun.Error, "concurrency limit")
	stats, err := s.Stats(t.Context(), "slow", 0, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, stats[0].Running)
	require.NoError(t, s.StopRun(id))
	waitFor(t, time.Second, func() bool { return s.Tasks()[1].State == "idle" }, "backoff did not stop")
	require.Equal(t, TaskStatusCancelled, s.Tasks()[1].LastRun.Status)
	require.EqualValues(t, 1, attempts.Load())
	s.runTask("other", TaskTriggerManual, nil)
	require.EqualValues(t, 1, other.Load())
	require.Zero(t, alerts.Load())
	stats, err = s.Stats(t.Context(), "other", 0, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, stats[0].Skipped)
	require.EqualValues(t, 100, stats[0].SuccessRate)
}

func TestAttemptTimeoutAndPanicAlert(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	calls := 0
	RegisterFunc("timeout", func(ctx context.Context) error {
		calls++
		if calls == 1 {
			<-ctx.Done()
			return ctx.Err()
		}
		return ctx.Err()
	})
	RegisterFunc("panic", func(context.Context) error { panic("boom") })
	s := startScheduler(t, &SchedulerConfig{Enable: true, Tasks: map[string]TaskConfig{
		"timeout": {Spec: farSpec, Timeout: 20 * time.Millisecond, Retry: 1, RetryInterval: time.Millisecond},
		"panic":   {Spec: farSpec, Retry: 2},
	}})
	var alerts []TaskLog
	SetFailureHandler(func(_ context.Context, log TaskLog) { alerts = append(alerts, log) })
	t.Cleanup(func() { SetFailureHandler(nil) })
	s.runTask("timeout", TaskTriggerManual, nil)
	require.Equal(t, 2, calls)
	require.Empty(t, alerts)
	s.runTask("panic", TaskTriggerManual, nil)
	require.Len(t, alerts, 1)
	require.Equal(t, TaskStatusPanic, alerts[0].Status)
	require.Zero(t, alerts[0].RetryCount)
}

func TestTimeoutAndResetAcrossSchedulers(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	RegisterResident(&testCommand{name: "report", fn: func(c context.Context) error { <-c.Done(); return c.Err() }}, farSpec)
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t), Tasks: map[string]TaskConfig{
		"report": {Timeout: time.Minute, Concurrent: true, Enable: boolPtr(false)},
	}}
	a, b := startScheduler(t, cfg), startScheduler(t, cfg)
	withDefaultScheduler(t, a)
	mux := http.NewServeMux()
	RegisterGovernorHandlers(func(path string, h http.HandlerFunc) { mux.HandleFunc(path, h) })
	post := func(path, body string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/worker/tasks/"+path, bytes.NewBufferString(body)))
		return rec.Code
	}
	require.Equal(t, 400, post("update", `{"task":"report","timeout":"-1s"}`))
	require.Equal(t, 400, post("update", `{"task":"report","timeout":"invalid"}`))
	require.Equal(t, 200, post("update", `{"task":"report","timeout":"15ms","spec":"@every 1h","enabled":true,"concurrent":false}`))
	require.NoError(t, b.reload(t.Context(), b.getStore()))
	require.Equal(t, "15ms", b.Tasks()[0].Timeout)
	b.runTask("report", TaskTriggerManual, nil)
	require.Equal(t, TaskStatusTimeout, b.Tasks()[0].LastRun.Status)
	require.Equal(t, 200, post("update", `{"task":"report","timeout":"0"}`))
	require.NoError(t, b.reload(t.Context(), b.getStore()))
	require.Empty(t, b.Tasks()[0].Timeout)
	store := a.getStore()
	require.NoError(t, store.db.Table(store.stateTable).Where("task = ?", "report").Update("timeout_ns", -1).Error)
	require.NoError(t, b.reload(t.Context(), b.getStore()))
	require.Equal(t, "1m0s", b.Tasks()[0].Timeout)
	require.Equal(t, "1m0s", startScheduler(t, cfg).Tasks()[0].Timeout)
	require.Equal(t, 200, post("update", `{"task":"report","timeout":"0"}`))
	require.Equal(t, 400, post("reset", `{"task":"unknown"}`))
	require.Equal(t, 200, post("reset", `{"task":"report"}`))
	require.NoError(t, b.reload(t.Context(), b.getStore()))
	for _, s := range []*Scheduler{a, b, startScheduler(t, cfg)} {
		info := s.Tasks()[0]
		require.Equal(t, "1m0s", info.Timeout)
		require.False(t, info.Enabled)
		require.True(t, info.Concurrent)
		require.Equal(t, farSpec, info.Spec)
		require.Nil(t, info.NextRunAt)
	}
}

func TestHeartbeatAndLateCompletion(t *testing.T) {
	ctx := t.Context()
	s := NewScheduler(&SchedulerConfig{Store: registerTestDB(t)})
	store, err := s.initStore()
	require.NoError(t, err)
	require.NotNil(t, store)
	r := &activeRun{RunInfo: RunInfo{RunID: "one", Task: "report", StartAt: time.Now().Add(-2 * time.Minute)}, ctx: ctx}
	require.NoError(t, s.beginLog(store, r))
	expire := func() {
		res := store.runningLog(ctx, r.logID, r.RunID).Update("heartbeat_at", r.StartAt.Unix())
		require.NoError(t, res.Error)
		require.EqualValues(t, 1, res.RowsAffected)
	}
	expire()
	active, err := store.refreshHeartbeat(ctx, r)
	require.NoError(t, err)
	require.True(t, active)
	require.NoError(t, s.recoverInterrupted(ctx, store))
	rows, _, err := s.Logs(ctx, LogQuery{Summary: true})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, TaskStatusRunning, rows[0].Status)
	require.Greater(t, rows[0].HeartbeatAt, r.StartAt.Unix())

	expire()
	require.NoError(t, s.recoverInterrupted(ctx, store))
	active, err = store.refreshHeartbeat(ctx, r)
	require.NoError(t, err)
	require.False(t, active)
	require.Empty(t, s.recordLog(r, TaskStatusSuccess, ""))
	rows, _, err = s.Logs(ctx, LogQuery{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, TaskStatusInterrupted, rows[0].Status)
}

func TestStartLogFailurePolicy(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	var calls int
	RegisterResident(&testCommand{name: "report", fn: func(context.Context) error { calls++; return nil }}, farSpec)
	for _, policy := range []string{"stop", "memory"} {
		s := startScheduler(t, &SchedulerConfig{Enable: true, Store: registerTestDB(t), StoreFailurePolicy: policy})
		store := s.getStore()
		require.NoError(t, store.db.Exec("CREATE TRIGGER reject_start BEFORE INSERT ON "+store.quote(store.logTable)+
			" WHEN NEW.status = 'running' BEGIN SELECT RAISE(ABORT, 'cannot insert'); END").Error)
		s.runTask("report", TaskTriggerManual, nil)
		if policy == "stop" {
			require.Zero(t, calls)
			require.Equal(t, TaskStatusFailed, s.Tasks()[0].LastRun.Status)
		} else {
			require.Equal(t, 1, calls)
			require.Equal(t, TaskStatusSuccess, s.Tasks()[0].LastRun.Status)
		}
	}
}

func TestStatsAndRecoverInterrupted(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t)}
	// 显式触发两次并发巡检，避免启动时的后台巡检抢先处理测试数据。
	a, b := NewScheduler(cfg), NewScheduler(cfg)
	store, initErr := a.initStore()
	require.NoError(t, initErr)
	require.NotNil(t, store)
	other, initErr := b.initStore()
	require.NoError(t, initErr)
	require.NotNil(t, other)
	var notified atomic.Int32
	onFailure := func(ctx context.Context, log TaskLog) {
		assert.Equal(t, TaskStatusInterrupted, log.Status)
		notified.Add(1)
	}
	a.SetFailureHandler(onFailure)
	b.SetFailureHandler(onFailure)
	now := time.Now().Unix()
	ctx := t.Context()
	for i, status := range []string{TaskStatusSuccess, TaskStatusTimeout, TaskStatusCancelled, TaskStatusSkipped, TaskStatusRunning, TaskStatusRunning} {
		log := TaskLog{RunID: fmt.Sprint(i), Task: "daily", Status: status, StartAt: now - 120, CreateAt: now - 120, DurationMs: 10}
		if i == 4 {
			log.HeartbeatAt = now - 110
		}
		if i == 5 {
			log.HeartbeatAt = now
		}
		require.NoError(t, store.AppendLog(ctx, &log))
	}
	var wg sync.WaitGroup
	for _, s := range []*Scheduler{a, b} {
		wg.Go(func() { assert.NoError(t, s.recoverInterrupted(ctx, s.getStore())) })
	}
	wg.Wait()
	require.EqualValues(t, 1, notified.Load())
	stats, err := a.Stats(ctx, "daily", now-130, now)
	require.NoError(t, err)
	require.Len(t, stats, 1)
	st := stats[0]
	require.EqualValues(t, 6, st.Total)
	require.EqualValues(t, 1, st.Interrupted)
	require.EqualValues(t, 1, st.Running)
	require.EqualValues(t, 2, st.Failed)
	require.InDelta(t, 100.0/3, st.SuccessRate, 0.001)
	require.InDelta(t, 10020.0/3, st.AverageDurationMs, 0.001)
	require.NoError(t, a.Start())
	t.Cleanup(a.Stop)
	withDefaultScheduler(t, a)
	rec := httptest.NewRecorder()
	handleStats(rec, httptest.NewRequest("GET", "/worker/stats?task=daily", nil))
	require.Equal(t, 200, rec.Code)
	require.Contains(t, rec.Body.String(), `"interrupted":1`)
	rec = httptest.NewRecorder()
	handleStats(rec, httptest.NewRequest("GET", "/worker/stats?start=2&end=1", nil))
	require.Equal(t, 400, rec.Code)
	removed, err := store.CleanupLogs(ctx, now)
	require.NoError(t, err)
	require.EqualValues(t, 5, removed)
}

func TestDynamicDistributedUpdateAndReset(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	var calls atomic.Int32
	RegisterFunc("report", func(context.Context) error { calls.Add(1); return nil })
	dsn := registerTestDB(t)
	spec := "@every 1h"
	cfg := &SchedulerConfig{
		Enable:       true,
		Store:        dsn,
		SyncInterval: time.Hour,
		Tasks:        map[string]TaskConfig{"report": {Spec: spec, Distributed: false}},
	}
	a, b := startScheduler(t, cfg), startScheduler(t, cfg)
	withDefaultScheduler(t, a)
	mux := http.NewServeMux()
	RegisterGovernorHandlers(func(path string, h http.HandlerFunc) { mux.HandleFunc(path, h) })
	post := func(path, body string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/worker/tasks/"+path, bytes.NewBufferString(body)))
		return rec.Code
	}

	// 1. 动态开启 distributed：同步到另一实例并对齐 @every 计划时间，触发走租约去重。
	require.Equal(t, 200, post("update", `{"task":"report","distributed":true}`))
	require.True(t, a.Tasks()[0].Distributed)
	require.NoError(t, b.reload(t.Context(), b.getStore()))
	require.True(t, b.Tasks()[0].Distributed)
	require.NotNil(t, a.Tasks()[0].NextRunAt)
	require.NotNil(t, b.Tasks()[0].NextRunAt)
	require.True(t, a.Tasks()[0].NextRunAt.Equal(*b.Tasks()[0].NextRunAt))
	a.mu.Lock()
	entryA := a.entries["report"]
	a.mu.Unlock()
	b.mu.Lock()
	entryB := b.entries["report"]
	b.mu.Unlock()
	a.runTask("report", TaskTriggerImmediately, entryA)
	b.runTask("report", TaskTriggerImmediately, entryB)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, TaskStatusSkipped, b.Tasks()[0].LastRun.Status)

	// 2. 数据库已开启分布式时，memory 策略实例拒绝启动；未注册任务状态不被误删。
	memCfg := &SchedulerConfig{
		Enable:             true,
		Store:              dsn,
		StoreFailurePolicy: "memory",
		Tasks:              map[string]TaskConfig{"report": {Spec: spec, Distributed: false}},
	}
	mem := NewScheduler(memCfg)
	require.ErrorContains(t, mem.Start(), "distributed tasks")
	require.ErrorContains(t, mem.Start(), "distributed tasks")
	store := a.getStore()
	require.NoError(t, store.saveTask(t.Context(), "other_node_task", TaskConfig{Spec: farSpec}, nil))
	fresh := startScheduler(t, cfg)
	require.True(t, fresh.Tasks()[0].Distributed)
	_, err := store.loadTask(t.Context(), "other_node_task")
	require.NoError(t, err)

	// 3. 动态关闭 distributed：reload 后生效，claim 对非分布式任务返回 false。
	require.Equal(t, 200, post("update", `{"task":"report","distributed":false}`))
	require.False(t, a.Tasks()[0].Distributed)
	require.NoError(t, b.reload(t.Context(), b.getStore()))
	require.False(t, b.Tasks()[0].Distributed)
	run := &activeRun{RunInfo: RunInfo{Task: "report", RunID: "stale", Trigger: TaskTriggerCron}, slot: time.Now().Unix()}
	acquired, err := store.claim(t.Context(), run, spec)
	require.NoError(t, err)
	require.False(t, acquired)

	// 4. 先设为 true 再 ResetTask，恢复代码/TOML 默认 false 并同步到其他实例与新启动实例。
	require.Equal(t, 200, post("update", `{"task":"report","distributed":true}`))
	require.Equal(t, 200, post("reset", `{"task":"report"}`))
	require.NoError(t, b.reload(t.Context(), b.getStore()))
	for _, s := range []*Scheduler{a, b, startScheduler(t, cfg)} {
		require.False(t, s.Tasks()[0].Distributed)
	}

	// 5. 无 store 或 memory 策略下禁止动态开启 distributed。
	for _, restrictedCfg := range []*SchedulerConfig{
		{Enable: true, Tasks: map[string]TaskConfig{"report": {Spec: farSpec}}},
		{Enable: true, Store: dsn, StoreFailurePolicy: "memory", Tasks: map[string]TaskConfig{"report": {Spec: farSpec}}},
	} {
		s := startScheduler(t, restrictedCfg)
		withDefaultScheduler(t, s)
		require.Equal(t, 400, post("update", `{"task":"report","distributed":true}`))
		require.False(t, s.Tasks()[0].Distributed)
	}
}

func TestInstanceIdentityAndDynamicDisplayNameEdit(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	conf.Reset()
	t.Cleanup(conf.Reset)

	// 1. 验证 TOML 解析 instanceId / hostName 与自动兜底规则。
	require.NoError(t, conf.LoadFromReader(bytes.NewBufferString(`
[jupiter.cron.worker]
enable = true
instanceId = "worker-a"
hostName = "node-a"
`), toml.Unmarshal))
	cfgFromConf := SchedulerConfigFromConf()
	require.Equal(t, "worker-a", cfgFromConf.InstanceID)
	require.Equal(t, "node-a", cfgFromConf.HostName)

	t.Setenv("APP_INSTANCE", "")
	t.Setenv("POD_NAME", "")
	auto := NewScheduler(&SchedulerConfig{Enable: true})
	require.NotEmpty(t, auto.HostName())
	require.Equal(t, fmt.Sprintf("%s:%d", auto.HostName(), os.Getpid()), auto.InstanceID())

	t.Setenv("APP_INSTANCE", "env-instance-1")
	envInst := NewScheduler(&SchedulerConfig{Enable: true})
	require.Equal(t, "env-instance-1", envInst.InstanceID())

	// 2. 验证两台节点写入日志带 instance_id / hostname，支持按 instance_id 筛选。
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	RegisterResident(&testCommand{name: "report", fn: func(ctx context.Context) error {
		Writeln(ctx, "hello")
		select {
		case ready <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}, farSpec, WithDisplayName("默认报表"), WithDescription("默认描述"), WithGroup("默认组"))

	dsn := registerTestDB(t)
	cfgA := &SchedulerConfig{Enable: true, Store: dsn, InstanceID: "node-a", HostName: "host-a", SyncInterval: time.Hour}
	cfgB := &SchedulerConfig{Enable: true, Store: dsn, InstanceID: "node-b", HostName: "host-b", SyncInterval: time.Hour}
	a, b := startScheduler(t, cfgA), startScheduler(t, cfgB)
	withDefaultScheduler(t, a)
	mux := http.NewServeMux()
	RegisterGovernorHandlers(func(path string, h http.HandlerFunc) { mux.HandleFunc(path, h) })
	requestJSON := func(method, target, body string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, target, bytes.NewBufferString(body)))
		var out map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return rec.Code, out
	}

	// 手动触发 node-a 并检查 run 响应与运行中 runs[]。
	code, runResp := requestJSON(http.MethodPost, "/worker/tasks/run", `{"task":"report"}`)
	require.Equal(t, http.StatusOK, code)
	runData := runResp["data"].(map[string]any)
	require.Equal(t, "node-a", runData["instance_id"])
	require.Equal(t, "host-a", runData["hostname"])
	<-ready

	infoA, ok := a.Task("report")
	require.True(t, ok)
	require.Equal(t, "node-a", infoA.InstanceID)
	require.Equal(t, "host-a", infoA.HostName)
	require.Len(t, infoA.Runs, 1)
	require.Equal(t, "node-a", infoA.Runs[0].InstanceID)
	require.Equal(t, "host-a", infoA.Runs[0].HostName)
	close(release)
	waitFor(t, time.Second, func() bool {
		info, _ := a.Task("report")
		return len(info.Runs) == 0 && info.LastRun != nil && info.LastRun.Status == TaskStatusSuccess
	}, "node-a run should finish")

	// node-b 也执行一次。
	b.runTask("report", TaskTriggerManual, nil)

	// 默认 Summary 列表与 includeOutput=true 及详情接口都应包含 instance_id / hostname。
	for _, url := range []string{
		"/worker/logs?instance_id=node-a",
		"/worker/logs?instance_id=node-a&includeOutput=true",
	} {
		code, resp := requestJSON(http.MethodGet, url, "")
		require.Equal(t, http.StatusOK, code)
		data := resp["data"].(map[string]any)
		require.EqualValues(t, 1, data["total"])
		list := data["list"].([]any)
		require.Len(t, list, 1)
		row := list[0].(map[string]any)
		require.Equal(t, "node-a", row["instance_id"])
		require.Equal(t, "host-a", row["hostname"])
		detailCode, detailResp := requestJSON(http.MethodGet, fmt.Sprintf("/worker/logs/detail?id=%v", row["id"]), "")
		require.Equal(t, http.StatusOK, detailCode)
		detail := detailResp["data"].(map[string]any)
		require.Equal(t, "node-a", detail["instance_id"])
		require.Equal(t, "host-a", detail["hostname"])
	}

	// 3. 在线编辑 display_name / description / group，断言接口返回最新完整任务详情并同步到其他实例与新实例。
	code, updResp := requestJSON(http.MethodPost, "/worker/tasks/update",
		`{"task":"report","display_name":"新报表","description":"新描述","group":"运营"}`)
	require.Equal(t, http.StatusOK, code)
	updData := updResp["data"].(map[string]any)
	require.Equal(t, "report", updData["task"])
	require.Equal(t, "report", updData["name"])
	require.Equal(t, "新报表", updData["display_name"])
	require.Equal(t, "新描述", updData["description"])
	require.Equal(t, "运营", updData["group"])
	require.Equal(t, "node-a", updData["instance_id"])
	require.Equal(t, "host-a", updData["hostname"])

	require.NoError(t, b.reload(t.Context(), b.getStore()))
	infoB, ok := b.Task("report")
	require.True(t, ok)
	require.Equal(t, "新报表", infoB.DisplayName)
	require.Equal(t, "新描述", infoB.Description)
	require.Equal(t, "运营", infoB.Group)

	restarted := startScheduler(t, cfgA)
	infoR, ok := restarted.Task("report")
	require.True(t, ok)
	require.Equal(t, "新报表", infoR.DisplayName)
	require.Equal(t, "新描述", infoR.Description)
	require.Equal(t, "运营", infoR.Group)

	// 4. 清空 display_name 时，Tasks() 回落显示命令名。
	code, clearResp := requestJSON(http.MethodPost, "/worker/tasks/update", `{"task":"report","display_name":""}`)
	require.Equal(t, http.StatusOK, code)
	clearData := clearResp["data"].(map[string]any)
	require.Equal(t, "report", clearData["display_name"])

	// 5. enable 接口也返回最新任务详情。
	code, enResp := requestJSON(http.MethodPost, "/worker/tasks/enable", `{"task":"report","enabled":false}`)
	require.Equal(t, http.StatusOK, code)
	enData := enResp["data"].(map[string]any)
	require.Equal(t, "report", enData["task"])
	require.Equal(t, false, enData["enabled"])
	require.Equal(t, "paused", enData["state"])

	// 6. reset 接口恢复默认展示信息并返回完整任务详情，同步到其他实例与新实例。
	code, rstResp := requestJSON(http.MethodPost, "/worker/tasks/reset", `{"task":"report"}`)
	require.Equal(t, http.StatusOK, code)
	rstData := rstResp["data"].(map[string]any)
	require.Equal(t, "report", rstData["task"])
	require.Equal(t, true, rstData["reset"])
	require.Equal(t, "默认报表", rstData["display_name"])
	require.Equal(t, "默认描述", rstData["description"])
	require.Equal(t, "默认组", rstData["group"])

	require.NoError(t, b.reload(t.Context(), b.getStore()))
	for _, s := range []*Scheduler{a, b, startScheduler(t, cfgA)} {
		info, _ := s.Task("report")
		require.Equal(t, "默认报表", info.DisplayName)
		require.Equal(t, "默认描述", info.Description)
		require.Equal(t, "默认组", info.Group)
	}

	// 7. 纯内存模式同样支持编辑 display_name 与 reset 恢复默认。
	mem := startScheduler(t, &SchedulerConfig{Enable: true, InstanceID: "mem-1", HostName: "mem-host"})
	withDefaultScheduler(t, mem)
	code, memUpd := requestJSON(http.MethodPost, "/worker/tasks/update", `{"task":"report","display_name":"内存报表"}`)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "内存报表", memUpd["data"].(map[string]any)["display_name"])
	code, memRst := requestJSON(http.MethodPost, "/worker/tasks/reset", `{"task":"report"}`)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "默认报表", memRst["data"].(map[string]any)["display_name"])
}
