package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func managementMux(t *testing.T, s *Scheduler) *http.ServeMux {
	t.Helper()
	withDefaultScheduler(t, s)
	mux := http.NewServeMux()
	RegisterGovernorHandlers(func(path string, h http.HandlerFunc) { mux.HandleFunc(path, h) })
	return mux
}

func managementRequest(t *testing.T, mux *http.ServeMux, method, path, body string, want int) string {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, "/worker/"+path, strings.NewReader(body)))
	require.Equal(t, want, rec.Code, rec.Body.String())
	return rec.Body.String()
}

func TestWorkerInstanceLifecycle(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t), InstanceID: "node", TablePrefix: "team_"}
	a, b := startScheduler(t, cfg), startScheduler(t, cfg)
	ctx := t.Context()
	mux := managementMux(t, b)
	body := managementRequest(t, mux, "GET", "instances", "", 200)
	require.Contains(t, body, a.sessionID)
	require.Contains(t, body, b.sessionID)
	require.NotEqual(t, a.sessionID, b.sessionID)
	check := func(online, stopped bool) {
		t.Helper()
		list, err := b.Instances(ctx)
		require.NoError(t, err)
		require.Len(t, list, 2)
		for _, v := range list {
			require.Positive(t, v.StartedAt)
			require.Equal(t, v.SessionID == b.sessionID, v.Current)
			if v.Current {
				require.True(t, v.Online)
				continue
			}
			require.Equal(t, online, v.Online)
			require.Equal(t, stopped, v.StoppedAt != 0)
		}
	}
	check(true, false)
	store := a.getStore()
	require.NoError(t, store.db.Table(store.instanceTable).Where("session_id = ?", a.sessionID).Update("heartbeat_at", 1).Error)
	check(false, false)
	require.NoError(t, a.registerInstance(ctx, store))
	check(true, false)
	a.Stop()
	check(false, true)
	require.NoError(t, store.db.Migrator().DropTable(store.instanceTable))
	_, err := openTaskStore(cfg.Store, cfg.TablePrefix, "validate", "")
	require.ErrorContains(t, err, "team_worker_instances")
	require.False(t, store.db.Migrator().HasTable(store.instanceTable))
}

func TestWorkerRemoteStreamAndStop(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	next := make(chan struct{})
	RegisterResident(&testCommand{name: "batch", fn: func(ctx context.Context) error {
		Writeln(ctx, "中文第一批")
		if err := SetProgress(ctx, 25); err != nil {
			return err
		}
		select {
		case <-next:
		case <-ctx.Done():
			return ctx.Err()
		}
		Writeln(ctx, "第二批🚀")
		if err := SetProgress(ctx, 75); err != nil {
			return err
		}
		<-ctx.Done()
		Writeln(ctx, "收尾")
		return ctx.Err()
	}}, farSpec)
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t), InstanceID: "a", OutputFlushInterval: 20 * time.Millisecond}
	a := startScheduler(t, cfg)
	cfg.InstanceID = "b"
	b := startScheduler(t, cfg)
	mux := managementMux(t, b)
	id, err := a.RunOnceID("batch")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	check := func(percent int, text string) {
		t.Helper()
		waitFor(t, 2*time.Second, func() bool {
			logs, _, err := b.Logs(ctx, LogQuery{Task: "batch"})
			return err == nil && len(logs) == 1 && logs[0].Progress == percent && logs[0].Output == text && logs[0].Status == TaskStatusRunning
		}, "in-flight progress and output")
	}
	check(25, "中文第一批\n")
	list, err := a.Running(ctx, "", "")
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, 25, list[0].Progress)
	body := managementRequest(t, mux, "GET", "tasks/running?task=batch&instance_id=a", "", 200)
	require.Contains(t, body, id)
	require.Contains(t, body, `"progress":25`)
	require.NotContains(t, body, "中文第一批")
	require.NotContains(t, managementRequest(t, mux, "GET", "tasks/running?instance_id=b", "", 200), id)
	detail := managementRequest(t, mux, "GET", "tasks/detail?task=batch", "", 200)
	require.Contains(t, detail, `"state":"running"`)
	require.Contains(t, detail, id)
	require.NotContains(t, detail, "中文第一批")
	require.Contains(t, managementRequest(t, mux, "GET", "tasks/detail?task=batch&includeOutput=true", "", 200), "中文第一批")
	writer := &streamWriter{ResponseRecorder: httptest.NewRecorder(), ready: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		mux.ServeHTTP(writer, httptest.NewRequestWithContext(ctx, "GET", "/worker/logs/stream?run_id="+id, nil))
	}()
	select {
	case <-writer.ready:
	case <-time.After(2 * time.Second):
		t.Fatal("remote stream did not open")
	}
	close(next)
	check(75, "中文第一批\n第二批🚀\n")
	managementRequest(t, mux, "POST", "tasks/stop", fmt.Sprintf(`{"run_id":%q}`, id), 200)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("remote stream did not close")
	}
	events := writer.Body.String()
	for _, text := range []string{"中文第一批", "第二批🚀", "收尾", "event: end", "event: progress\ndata: 25", "event: progress\ndata: 75"} {
		require.Equal(t, 1, strings.Count(events, text), events)
	}
	logs, total, err := b.Logs(ctx, LogQuery{})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, TaskStatusCancelled, logs[0].Status)
	require.True(t, logs[0].StopRequested)
	require.Equal(t, 75, logs[0].Progress)
	require.Equal(t, "中文第一批\n第二批🚀\n收尾\n", logs[0].Output)
	managementRequest(t, mux, "POST", "tasks/stop", fmt.Sprintf(`{"run_id":%q}`, id), 404)
	managementRequest(t, mux, "GET", "logs/stream?run_id="+id, "", 404)
}

func TestWorkerProgressAndMemoryRetry(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	require.Error(t, SetProgress(nil, 1))
	require.Error(t, SetProgress(t.Context(), 1))
	ctx, out := withOutput(t.Context())
	require.Error(t, SetProgress(ctx, -1))
	require.Error(t, SetProgress(ctx, 101))
	require.NoError(t, SetProgress(ctx, 100))
	require.NoError(t, SetProgress(ctx, 0))
	require.Zero(t, out.progress.Load())
	var calls atomic.Int32
	RegisterManual(&testCommand{name: "job", fn: func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			if err := SetProgress(ctx, 48); err != nil {
				return err
			}
			return errors.New("expected")
		}
		return nil
	}})
	s := startScheduler(t, &SchedulerConfig{Enable: true})
	instances, err := s.Instances(ctx)
	require.NoError(t, err)
	require.Len(t, instances, 1)
	require.True(t, instances[0].Online)
	s.runTask("job", TaskTriggerManual, nil)
	first := s.Tasks()[0].LastRun
	require.Equal(t, 48, first.Progress)
	id, err := s.RetryRun(ctx, first.RunID)
	require.NoError(t, err)
	waitFor(t, time.Second, func() bool { return s.Tasks()[0].LastRun.RunID == id }, "new result")
	result := s.Tasks()[0].LastRun
	require.Equal(t, first.RunID, result.RetryOf)
	require.Equal(t, 100, result.Progress)
	_, err = s.RetryRun(ctx, id)
	require.Error(t, err)
	_, err = s.RetryRun(ctx, first.RunID)
	require.ErrorIs(t, err, errRunNotFound)
}

func TestWorkerRetryByLogAndPermissions(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	var calls atomic.Int32
	RegisterManual(&testCommand{name: "sync", fn: func(context.Context) error { calls.Add(1); return nil }})
	RegisterCLI("restricted", func(context.Context) error { calls.Add(100); return nil })
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t)}
	a, b := startScheduler(t, cfg), startScheduler(t, cfg)
	mux := managementMux(t, b)
	store := a.getStore()
	ctx := t.Context()
	for _, status := range []string{TaskStatusSuccess, TaskStatusRunning, TaskStatusSkipped, TaskStatusCancelled} {
		require.NoError(t, store.AppendLog(ctx, &TaskLog{Task: "sync", Status: status, RunID: status}))
		_, err := b.RetryRun(ctx, status)
		require.Error(t, err)
	}
	require.NoError(t, store.AppendLog(ctx, &TaskLog{Task: "restricted", Status: TaskStatusFailed, RunID: "sensitive"}))
	managementRequest(t, mux, "POST", "tasks/retry", `{"run_id":"sensitive"}`, 400)
	managementRequest(t, mux, "POST", "tasks/retry", `{"id":1,"run_id":"both"}`, 400)
	managementRequest(t, mux, "POST", "tasks/retry", `{"run_id":"missing"}`, 404)
	for i, status := range []string{TaskStatusFailed, TaskStatusPanic, TaskStatusTimeout, TaskStatusInterrupted} {
		parent := TaskLog{Task: "sync", Status: status, RunID: status}
		if i == 0 {
			parent.RunID = ""
		}
		require.NoError(t, store.AppendLog(ctx, &parent))
		body := fmt.Sprintf(`{"run_id":%q}`, parent.RunID)
		if i == 0 {
			body = fmt.Sprintf(`{"id":%d}`, parent.ID)
		}
		resp := managementRequest(t, mux, "POST", "tasks/retry", body, 200)
		var reply struct{ Data RunInfo }
		require.NoError(t, json.Unmarshal([]byte(resp), &reply))
		require.NotEmpty(t, reply.Data.RunID)
		waitFor(t, time.Second, func() bool {
			info, _ := b.Task("sync")
			return info.LastRun != nil && info.LastRun.RunID == reply.Data.RunID && len(info.Runs) == 0
		}, "retried")
		logs, _, err := a.Logs(ctx, LogQuery{Task: "sync"})
		require.NoError(t, err)
		require.Equal(t, TaskStatusSuccess, logs[0].Status)
		require.Equal(t, parent.RunID, logs[0].RetryOf)
		require.Equal(t, parent.ID, logs[0].RetryOfID)
		require.Equal(t, status, logs[1].Status)
		require.Equal(t, 100, logs[0].Progress)
	}
	require.EqualValues(t, 4, calls.Load())
}

func TestWorkerFlushRecoveryAndTruncation(t *testing.T) {
	name := registerTestDB(t)
	store, err := newTaskStore(name, "")
	require.NoError(t, err)
	ctx, out := withOutput(t.Context())
	out.limit = 9
	entry := TaskLog{Task: "flush", RunID: "one", Status: TaskStatusRunning}
	require.NoError(t, store.AppendLog(ctx, &entry))
	r := &activeRun{RunInfo: entry.runInfo(), logID: entry.ID, output: out}
	var cursor flushCursor
	Writeln(ctx, "abc")
	require.NoError(t, cursor.flush(ctx, store, r))
	require.NoError(t, store.db.Exec("CREATE TRIGGER reject_output BEFORE UPDATE OF output ON m_worker_task_logs BEGIN SELECT RAISE(ABORT,'reject output'); END;").Error)
	require.NoError(t, cursor.flush(ctx, store, r))
	Writeln(ctx, "中文")
	require.ErrorContains(t, cursor.flush(ctx, store, r), "reject output")
	require.NoError(t, store.db.Exec("DROP TRIGGER reject_output").Error)
	require.NoError(t, cursor.flush(ctx, store, r))
	require.NoError(t, SetProgress(ctx, 55))
	require.NoError(t, cursor.flush(ctx, store, r))
	logs, _, err := store.QueryLogs(ctx, LogQuery{})
	require.NoError(t, err)
	require.Equal(t, "abc\n中", logs[0].Output)
	require.Equal(t, 55, logs[0].Progress)
	require.True(t, logs[0].OutputTruncated)
}

func TestWorkerManagementErrors(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	s := startScheduler(t, &SchedulerConfig{Enable: true})
	mux := managementMux(t, s)
	for _, path := range []string{"tasks/detail", "tasks/running", "instances"} {
		managementRequest(t, mux, "POST", path, "", 405)
	}
	managementRequest(t, mux, "GET", "tasks/retry", "", 405)
	managementRequest(t, mux, "POST", "tasks/retry", "{}", 400)
	managementRequest(t, mux, "GET", "tasks/detail", "", 400)
	managementRequest(t, mux, "GET", "tasks/detail?task=missing", "", 404)
	managementRequest(t, mux, "GET", "logs/stream", "", 400)
	managementRequest(t, mux, "GET", "logs/stream?run_id=missing", "", 404)
}

func TestWorkerRemoteStopPreventsFastRetry(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	var attempts atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	RegisterFunc("fast", func(ctx context.Context) error {
		if attempts.Add(1) == 1 {
			close(started)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
			}
		}
		return errors.New("would retry")
	})
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t), Tasks: map[string]TaskConfig{"fast": {Spec: farSpec, Retry: 1, RetryInterval: time.Millisecond}}}
	a, b := startScheduler(t, cfg), startScheduler(t, cfg)
	id, err := a.RunOnceID("fast")
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not start")
	}
	require.NoError(t, b.StopRun(id))
	close(release)
	waitFor(t, 2*time.Second, func() bool { return len(a.Tasks()[0].Runs) == 0 }, "stop during first attempt")
	last := a.Tasks()[0].LastRun
	require.True(t, last.StopRequested)
	require.Equal(t, TaskStatusCancelled, last.Status)
	require.Zero(t, last.RetryCount)
	require.EqualValues(t, 1, attempts.Load())
}

func TestWorkerInterruptedRetainsFlushedOutput(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	s := NewScheduler(&SchedulerConfig{Store: registerTestDB(t)})
	store, err := s.initStore()
	require.NoError(t, err)
	ctx, out := withOutput(t.Context())
	r := &activeRun{RunInfo: RunInfo{RunID: "lost", Task: "job", StartAt: time.Now().Add(-time.Minute)}, ctx: ctx, output: out}
	require.NoError(t, s.beginLog(store, r))
	require.NoError(t, SetProgress(ctx, 35))
	Writeln(ctx, "saved")
	var cursor flushCursor
	require.NoError(t, cursor.flush(ctx, store, r))
	Writeln(ctx, "not flushed")
	require.NoError(t, store.runningLog(ctx, r.logID, r.RunID).Update("heartbeat_at", 1).Error)
	require.NoError(t, s.recoverInterrupted(ctx, store))
	require.Error(t, cursor.flush(ctx, store, r))
	require.Empty(t, s.recordLog(r, TaskStatusSuccess, ""))
	require.Equal(t, 35, s.lastResults["job"].Progress)
	require.Equal(t, "saved\n", s.lastResults["job"].Output)
	logs, _, err := s.Logs(ctx, LogQuery{})
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Equal(t, 35, logs[0].Progress)
	require.Equal(t, "saved\n", logs[0].Output)
	require.Equal(t, TaskStatusInterrupted, logs[0].Status)
}

func TestWorkerRepeatedIgnoredFlush(t *testing.T) {
	store, err := newTaskStore(registerTestDB(t), "")
	require.NoError(t, err)
	ctx, out := withOutput(t.Context())
	entry := TaskLog{Task: "flush", RunID: "ignored", Status: TaskStatusRunning}
	require.NoError(t, store.AppendLog(ctx, &entry))
	r := &activeRun{RunInfo: entry.runInfo(), logID: entry.ID, output: out}
	var cursor flushCursor
	Writeln(ctx, "one")
	require.NoError(t, cursor.flush(ctx, store, r))
	require.NoError(t, store.db.Exec("CREATE TRIGGER skip_output BEFORE UPDATE OF output ON m_worker_task_logs BEGIN SELECT RAISE(IGNORE); END").Error)
	// 上一次写入已成功但应答丢失时，重发相同快照可以安全恢复增量写入。
	cursor.replace = true
	require.NoError(t, cursor.flush(ctx, store, r))
	require.False(t, cursor.replace)
	Writeln(ctx, "two")
	require.Error(t, cursor.flush(ctx, store, r))
	require.Error(t, cursor.flush(ctx, store, r))
	require.NoError(t, store.db.Exec("DROP TRIGGER skip_output").Error)
	Writeln(ctx, "three")
	require.NoError(t, cursor.flush(ctx, store, r))
	logs, _, err := store.QueryLogs(ctx, LogQuery{})
	require.NoError(t, err)
	require.Equal(t, "one\ntwo\nthree\n", logs[0].Output)
}

func TestWorkerStopRejectsOfflineOwner(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t)}
	owner, peer := startScheduler(t, cfg), startScheduler(t, cfg)
	store := peer.getStore()
	ctx := t.Context()
	// 进程退出时未能写入终态，执行心跳尚未过期。
	entry := TaskLog{RunID: "orphan", SessionID: owner.sessionID, Status: TaskStatusRunning, HeartbeatAt: time.Now().Unix()}
	require.NoError(t, store.AppendLog(ctx, &entry))
	owner.Stop()
	require.ErrorIs(t, peer.StopRun(entry.RunID), errRunNotFound)
	require.NoError(t, store.db.Table(store.instanceTable).Where("session_id = ?", owner.sessionID).Updates(map[string]any{"stopped_at": 0, "heartbeat_at": 1}).Error)
	require.ErrorIs(t, peer.StopRun(entry.RunID), errRunNotFound)
	logs, _, err := peer.Logs(ctx, LogQuery{})
	require.NoError(t, err)
	require.False(t, logs[0].StopRequested)
}
