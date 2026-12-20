package worker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchedulerSharedSettingsAndLease(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	var calls atomic.Int32
	RegisterFunc("sync", func(ctx context.Context) error { calls.Add(1); return nil })
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t), SyncInterval: 20 * time.Millisecond, Tasks: map[string]TaskConfig{"sync": {Spec: farSpec, Distributed: true}}}
	a, b := startScheduler(t, cfg), startScheduler(t, cfg)
	require.NotNil(t, a.Tasks()[0].NextRunAt)
	require.NoError(t, a.SetEnabled("sync", false))
	waitFor(t, time.Second, func() bool { return b.Tasks()[0].State == "paused" }, "pause should propagate")
	require.Nil(t, b.Tasks()[0].NextRunAt)
	spec := "@every 1h"
	require.NoError(t, b.UpdateTask(t.Context(), "sync", TaskUpdate{Spec: &spec, Enabled: boolPtr(true)}))
	waitFor(t, time.Second, func() bool { info := a.Tasks()[0]; return info.Spec == spec && info.Enabled }, "schedule should propagate")
	require.True(t, a.Tasks()[0].NextRunAt.Equal(*b.Tasks()[0].NextRunAt))
	// 即便第一个任务已经释放租约，同一调度周期仍不能被重复领取。
	run := &activeRun{RunInfo: RunInfo{Task: "sync", RunID: "first", Trigger: TaskTriggerCron}, slot: 123}
	other := &activeRun{RunInfo: RunInfo{Task: "sync", RunID: "second", Trigger: TaskTriggerCron}, slot: 123}
	first, second := a.getStore(), b.getStore()
	claim := func(store *taskStore, r *activeRun, want bool) {
		ok, err := store.claim(t.Context(), r, spec)
		require.NoError(t, err)
		require.Equal(t, want, ok)
	}
	claim(first, run, true)
	claim(second, other, false)
	require.NoError(t, first.renew(t.Context(), run))
	require.NoError(t, first.release(t.Context(), run))
	claim(second, other, false)
	other.slot++
	claim(second, other, true)
	require.NoError(t, first.release(t.Context(), run))
	require.Error(t, first.renew(t.Context(), run))
	require.NoError(t, second.renew(t.Context(), other))
	require.NoError(t, second.db.Table(second.leaseTable).Where("task = ?", "sync").Update("expires_at", 1).Error)
	run.slot = 125
	claim(first, run, true)
	require.Error(t, second.renew(t.Context(), other))
	require.NoError(t, first.release(t.Context(), run))
	a.mu.Lock()
	entry := a.entries["sync"]
	a.mu.Unlock()
	b.mu.Lock()
	otherEntry := b.entries["sync"]
	b.mu.Unlock()
	a.runTask("sync", TaskTriggerImmediately, entry)
	b.runTask("sync", TaskTriggerImmediately, otherEntry)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, TaskStatusSkipped, b.Tasks()[0].LastRun.Status)
}

// 两个调度器同时运行相同的秒级计划，短任务结束后仍需按计划时间去重。
func TestDistributedCronSameTick(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	var calls atomic.Int32
	RegisterFunc("tick", func(context.Context) error { calls.Add(1); return nil })
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t), Tasks: map[string]TaskConfig{
		"tick": {Spec: "@every 1s", Distributed: true},
	}}
	a, b := startScheduler(t, cfg), startScheduler(t, cfg)
	waitFor(t, 4*time.Second, func() bool {
		left, right := a.Tasks()[0].LastRun, b.Tasks()[0].LastRun
		return left != nil && right != nil && left.Status != TaskStatusRunning && right.Status != TaskStatusRunning &&
			(left.Status == TaskStatusSkipped || right.Status == TaskStatusSkipped)
	}, "both cron callbacks must complete")
	a.Stop()
	b.Stop()
	logs, _, err := a.Logs(t.Context(), LogQuery{Task: "tick"})
	require.NoError(t, err)
	// 调度器可能恰好跨秒启动，只检查两边都触发后的结果。
	var success, skipped int32
	for _, log := range logs {
		switch log.Status {
		case TaskStatusSuccess:
			success++
		case TaskStatusSkipped:
			skipped++
		default:
			t.Fatalf("unexpected execution: %+v", log)
		}
	}
	require.Positive(t, skipped)
	require.Equal(t, success, calls.Load())
}

func TestStoreFailureAndPermissions(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	RegisterCLI("restricted", func(context.Context) error { return nil })
	RegisterFunc("ordinary", func(context.Context) error { return nil })
	cfg := &SchedulerConfig{Enable: true, Store: "no-such-store", Tasks: map[string]TaskConfig{"restricted": {Spec: farSpec}}}
	require.ErrorIs(t, NewScheduler(cfg).Start(), errTaskStore)
	cfg.StoreFailurePolicy = "memory"
	s := startScheduler(t, cfg)
	require.Empty(t, s.entries)
	require.Error(t, s.SetEnabled("restricted", true))
	require.Error(t, s.RunOnce("restricted"))
	require.Error(t, s.RunOnce("ordinary"))
	require.NoError(t, Execute(t.Context(), "restricted"))
	withDefaultScheduler(t, s)
	rec := httptest.NewRecorder()
	handleTaskRun(rec, httptest.NewRequest("POST", "/worker/tasks/run", strings.NewReader(`{"task":"restricted"}`)))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Error(t, NewScheduler(&SchedulerConfig{Enable: true, Tasks: map[string]TaskConfig{"ordinary": {Distributed: true, Spec: farSpec}}}).Start())
}

func TestReplacedResidentLosesSchedulingPermission(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	RegisterResident(&testCommand{name: "old", fn: func(context.Context) error { return nil }}, farSpec)
	s := startScheduler(t, &SchedulerConfig{Enable: true})
	entry := s.entries["old"]
	var calls atomic.Int32
	RegisterFunc("old", func(context.Context) error { calls.Add(1); return nil })
	s.runTask("old", TaskTriggerCron, entry)
	assert.Zero(t, calls.Load())
	assert.Error(t, s.RunOnce("old"))
	RegisterManual(&testCommand{name: "old", fn: func(context.Context) error { calls.Add(1); return nil }})
	s.runTask("old", TaskTriggerCron, entry)
	assert.Zero(t, calls.Load())
}

func TestDistributedCancelledBeforeClaim(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: registerTestDB(t)})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	run := &activeRun{ctx: ctx, RunInfo: RunInfo{Task: "cancelled", RunID: "cancelled"}}
	status, _ := s.executeRun(run, TaskConfig{Distributed: true}, CommandFunc(func(context.Context) error {
		t.Fatal("cancelled run executed")
		return nil
	}))
	require.Equal(t, TaskStatusCancelled, status)
}

func TestCancelAndStreamOneRun(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	ready := make(chan struct{}, 2)
	RegisterFunc("job", func(ctx context.Context) error {
		Writeln(ctx, "中文输出")
		ready <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: registerTestDB(t), MaxOutputSize: 7, Tasks: map[string]TaskConfig{"job": {Spec: farSpec, Concurrent: true}}})
	withDefaultScheduler(t, s)
	mux := http.NewServeMux()
	RegisterGovernorHandlers(func(path string, h http.HandlerFunc) { mux.HandleFunc(path, h) })
	first, err := s.RunOnceID("job")
	require.NoError(t, err)
	second, err := s.RunOnceID("job")
	require.NoError(t, err)
	for range 2 {
		select {
		case <-ready:
		case <-time.After(time.Second):
			t.Fatal("task failed to start")
		}
	}
	require.Len(t, s.Tasks()[0].Runs, 2)
	require.Equal(t, "running", s.Tasks()[0].State)
	writer := &streamWriter{ResponseRecorder: httptest.NewRecorder(), ready: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		mux.ServeHTTP(writer, httptest.NewRequest("GET", "/worker/logs/stream?run_id="+first, nil))
	}()
	select {
	case <-writer.ready:
	case <-time.After(time.Second):
		t.Fatal("no live output")
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/worker/tasks/stop", strings.NewReader(fmt.Sprintf(`{"run_id":%q}`, first))))
	require.Equal(t, 200, rec.Code)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stream did not close")
	}
	assert.Contains(t, writer.Body.String(), "中文")
	assert.Contains(t, writer.Body.String(), `"output_truncated":true`)
	require.Error(t, s.StopRun(first))
	require.Len(t, s.Tasks()[0].Runs, 1)
	require.Equal(t, second, s.Tasks()[0].Runs[0].RunID)
	log := s.Tasks()[0].LastRun
	require.Equal(t, TaskStatusCancelled, log.Status)
	require.Equal(t, "中文", log.Output)
	require.True(t, log.OutputTruncated)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/worker/logs", nil))
	require.NotContains(t, rec.Body.String(), "中文")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", fmt.Sprintf("/worker/logs/detail?id=%d", log.ID), nil))
	require.Contains(t, rec.Body.String(), "中文")
	require.NoError(t, s.StopRun(second))
}

type streamWriter struct {
	*httptest.ResponseRecorder
	ready chan struct{}
}

func (w *streamWriter) Flush() {
	w.ResponseRecorder.Flush()
	if strings.Contains(w.Body.String(), "event: output") {
		select {
		case w.ready <- struct{}{}:
		default:
		}
	}
}

func TestRetentionAndUnavailableStore(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	name := registerTestDB(t)
	store, err := newTaskStore(name, "")
	require.NoError(t, err)
	entries := make([]TaskLog, 505)
	for i := range entries {
		entries[i].CreateAt = 1
	}
	entries[0].CreateAt = time.Now().Unix()
	require.NoError(t, store.db.Table(store.logTable).CreateInBatches(entries, 50).Error)
	RegisterResident(&testCommand{name: "job", fn: func(context.Context) error { return nil }}, farSpec)
	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: name, LogRetentionDays: 1})
	waitFor(t, 2*time.Second, func() bool { _, total, err := s.Logs(t.Context(), LogQuery{}); return err == nil && total == 1 }, "old logs should be deleted in batches")
	require.NoError(t, store.db.Migrator().DropTable(store.stateTable))
	require.Error(t, s.reload(t.Context(), store))
	require.Equal(t, "unavailable", s.Tasks()[0].State)
	require.ErrorIs(t, s.RunOnce("job"), errTaskStore)
}
