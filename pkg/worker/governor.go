// Copyright 2022 Douyu
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// response 管理端点统一 JSON 响应
type response struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func writeJSON(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	if code == 0 {
		code = http.StatusOK
	}
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeOK(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, response{Code: 0, Message: "ok", Data: data})
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, response{Code: code, Message: msg})
}

// currentScheduler 返回全局调度器；尚未启动时返回错误响应
func currentScheduler(w http.ResponseWriter) *Scheduler {
	s := DefaultScheduler()
	if s == nil || !s.isRunning() {
		writeError(w, http.StatusServiceUnavailable, "cron scheduler not started")
		return nil
	}
	return s
}

// handleTasks GET /worker/tasks 返回全部已注册命令及调度信息
func handleTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s := currentScheduler(w)
	if s == nil {
		return
	}
	tasks := s.Tasks()
	for _, task := range tasks {
		if task.LastRun != nil && task.LastRun.ID != 0 && r.URL.Query().Get("includeOutput") != "true" {
			task.LastRun.Output = ""
		}
	}
	writeOK(w, tasks)
}

// handleLogs GET /worker/logs?task=&status=&page=&pageSize=&start=&end= 分页查询执行日志
func handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s := currentScheduler(w)
	if s == nil {
		return
	}
	q := LogQuery{
		Summary:    r.URL.Query().Get("includeOutput") != "true",
		InstanceID: strings.TrimSpace(cmp.Or(r.URL.Query().Get("instance_id"), r.URL.Query().Get("instanceId"))),
		Task:       strings.TrimSpace(r.URL.Query().Get("task")),
		Status:     strings.TrimSpace(r.URL.Query().Get("status")),
	}
	if v := r.URL.Query().Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			q.Page = n
		}
	}
	if v := r.URL.Query().Get("pageSize"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			q.PageSize = n
		}
	}
	if v := r.URL.Query().Get("start"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			q.StartAt = n
		}
	}
	if v := r.URL.Query().Get("end"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			q.EndAt = n
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	logs, total, err := s.Logs(ctx, q)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeOK(w, map[string]any{
		"list":     logs,
		"total":    total,
		"page":     q.normalize().Page,
		"pageSize": q.normalize().PageSize,
	})
}

// enableRequest POST /worker/tasks/enable 请求体
type enableRequest struct {
	Task    string `json:"task"`
	Enabled *bool  `json:"enabled"`
}

type taskActionResponse struct {
	Task  string `json:"task"`
	Reset bool   `json:"reset,omitempty"`
	TaskInfo
}

func buildTaskActionResponse(s *Scheduler, name string, reset bool) any {
	info, ok := s.Task(name)
	if !ok {
		resp := map[string]any{"task": name}
		if reset {
			resp["reset"] = true
		}
		return resp
	}
	if info.LastRun != nil && info.LastRun.ID != 0 {
		info.LastRun.Output = ""
	}
	return taskActionResponse{Task: name, Reset: reset, TaskInfo: info}
}

// handleTaskEnable POST /worker/tasks/enable 开启或关闭常驻任务
func handleTaskEnable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s := currentScheduler(w)
	if s == nil {
		return
	}
	var req enableRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if req.Task == "" || req.Enabled == nil {
		writeError(w, http.StatusBadRequest, "task and enabled are required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := s.UpdateTask(governorChange(ctx, r), req.Task, TaskUpdate{Enabled: req.Enabled}); err != nil {
		writeTaskUpdateError(w, err)
		return
	}
	writeOK(w, buildTaskActionResponse(s, req.Task, false))
}

// handleTaskUpdate POST /worker/tasks/update 修改常驻任务的调度设置。
func handleTaskUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s := currentScheduler(w)
	if s == nil {
		return
	}
	var req struct {
		Task    string  `json:"task"`
		Timeout *string `json:"timeout"`
		TaskUpdate
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if req.Task == "" {
		writeError(w, http.StatusBadRequest, "task is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if req.Timeout != nil {
		d, err := time.ParseDuration(strings.TrimSpace(*req.Timeout))
		if err != nil || d < 0 {
			writeError(w, http.StatusBadRequest, "timeout must be a non-negative duration")
			return
		}
		req.TaskUpdate.Timeout = &d
	}
	if err := s.UpdateTask(governorChange(ctx, r), req.Task, req.TaskUpdate); err != nil {
		writeTaskUpdateError(w, err)
		return
	}
	writeOK(w, buildTaskActionResponse(s, req.Task, false))
}

func writeTaskUpdateError(w http.ResponseWriter, err error) {
	if errors.Is(err, errTaskStore) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

// runRequest POST /worker/tasks/run 请求体
type runRequest struct {
	Task string `json:"task"`
}

// handleTaskRun POST /worker/tasks/run 手动触发已授权的任务一次（异步）
func handleTaskRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s := currentScheduler(w)
	if s == nil {
		return
	}
	var req runRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if req.Task == "" {
		writeError(w, http.StatusBadRequest, "task is required")
		return
	}
	id, err := s.RunOnceID(req.Task)
	if errors.Is(err, errTaskStore) {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeOK(w, map[string]any{
		"task":        req.Task,
		"triggered":   true,
		"run_id":      id,
		"instance_id": s.InstanceID(),
		"hostname":    s.HostName(),
	})
}

func handleTaskReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	s := currentScheduler(w)
	if s == nil {
		return
	}
	var req runRequest
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.Task == "" {
		writeError(w, 400, "task is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := s.ResetTask(governorChange(ctx, r), req.Task); err != nil {
		writeTaskUpdateError(w, err)
		return
	}
	writeOK(w, buildTaskActionResponse(s, req.Task, true))
}

func handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "method not allowed")
		return
	}
	s := currentScheduler(w)
	if s == nil {
		return
	}
	q := r.URL.Query()
	var start, end int64
	for key, dst := range map[string]*int64{"start": &start, "end": &end} {
		if raw := q.Get(key); raw != "" {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || n < 0 {
				writeError(w, 400, "invalid "+key)
				return
			}
			*dst = n
		}
	}
	if end > 0 && start > end {
		writeError(w, 400, "start must not exceed end")
		return
	}
	if (start != 0 || end != 0) && s.getStore() == nil {
		writeError(w, 400, "time filters require a task store")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	stats, err := s.Stats(ctx, strings.TrimSpace(q.Get("task")), start, end)
	if err != nil {
		writeError(w, 500, "task stats query failed")
		return
	}
	writeOK(w, stats)
}

// RegisterGovernorHandlers registers worker management routes on the governor's mux.
func RegisterGovernorHandlers(register func(string, http.HandlerFunc)) {
	register("/worker/tasks/changes", manage(http.MethodGet, taskChanges))
	register("/worker/tasks/detail", manage(http.MethodGet, taskDetail))
	register("/worker/tasks/running", manage(http.MethodGet, runningTasks))
	register("/worker/tasks/retry", manage(http.MethodPost, retryTask))
	register("/worker/instances", manage(http.MethodGet, listInstances))
	register("/worker/tasks", handleTasks)
	register("/worker/logs", handleLogs)
	register("/worker/tasks/enable", handleTaskEnable)
	register("/worker/tasks/update", handleTaskUpdate)
	register("/worker/tasks/run", handleTaskRun)
	register("/worker/tasks/stop", handleTaskStop)
	register("/worker/tasks/reset", handleTaskReset)
	register("/worker/stats", handleStats)
	register("/worker/logs/stream", handleStream)
	register("/worker/logs/detail", handleLogDetail)
}

func handleTaskStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	s := currentScheduler(w)
	if s == nil {
		return
	}
	var req struct {
		RunID string `json:"run_id"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.RunID == "" {
		writeError(w, 400, "run_id is required")
		return
	}
	if err := s.StopRunContext(r.Context(), req.RunID); err != nil {
		if errors.Is(err, errTaskStore) {
			writeError(w, 503, "worker store unavailable")
			return
		}
		writeError(w, 404, err.Error())
		return
	}
	writeOK(w, map[string]any{"run_id": req.RunID, "cancellation_requested": true})
}

func handleLogDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "method not allowed")
		return
	}
	s := currentScheduler(w)
	if s == nil {
		return
	}
	id, err := strconv.ParseUint(r.URL.Query().Get("id"), 10, 64)
	if err != nil || id == 0 {
		writeError(w, 400, "log id is required")
		return
	}
	store := s.getStore()
	if store == nil {
		writeError(w, 404, "no log store")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var log TaskLog
	res := store.db.WithContext(ctx).Table(store.logTable).Where("id = ?", id).Limit(1).Find(&log)
	if res.Error != nil {
		writeError(w, 500, "log lookup failed")
		return
	}
	if res.RowsAffected == 0 {
		writeError(w, 404, "log not found")
		return
	}
	writeOK(w, log)
}

// SSE 本机直接读取缓冲区，其他实例按字符偏移读取已落库的增量。
func handleStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "method not allowed")
		return
	}
	s := currentScheduler(w)
	if s == nil {
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("run_id"))
	if id == "" {
		writeError(w, 400, "run_id is required")
		return
	}
	s.mu.Lock()
	run := s.active[id]
	var info RunInfo
	if run != nil {
		info = run.info()
	}
	s.mu.Unlock()
	var remote TaskLog
	var finished <-chan struct{}
	store := s.getStore()
	interval := 250 * time.Millisecond
	if run != nil {
		finished = run.done
	} else {
		if store == nil {
			writeError(w, 404, "run not active")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		res := store.db.WithContext(ctx).Table(store.logTable).
			Where("run_id = ? AND status = ? AND heartbeat_at > "+store.epoch()+" - ?", id, TaskStatusRunning, staleSeconds).
			Limit(1).Find(&remote)
		cancel()
		if res.Error != nil {
			writeError(w, 503, "worker store unavailable")
			return
		}
		if res.RowsAffected == 0 {
			writeError(w, 404, "run not active")
			return
		}
		info = remote.runInfo()
		interval = time.Second
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	control := http.NewResponseController(w)
	emit := func(event string, data any) error {
		_ = control.SetWriteDeadline(time.Now().Add(15 * time.Second))
		b, err := json.Marshal(data)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return err
		}
		return control.Flush()
	}
	if emit("start", info) != nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	heartbeat := time.NewTicker(5 * time.Second)
	defer heartbeat.Stop()
	offset := 0
	done := false
	progress := -1
	refresh := false
	for {
		var chunk string
		var truncated bool
		var current int
		if run != nil {
			chunk, truncated = run.output.snapshot(offset)
			offset += len(chunk)
			current = int(run.output.progress.Load())
		} else {
			if refresh {
				var tail TaskLog
				ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				res := store.db.WithContext(ctx).Table(store.logTable).
					Select("status, progress, output_truncated, SUBSTR(output, ?) AS output", offset+1).
					Where("id = ? AND run_id = ?", remote.ID, id).Limit(1).Find(&tail)
				cancel()
				if res.Error != nil || res.RowsAffected == 0 {
					_ = emit("error", "run log unavailable")
					return
				}
				tail.ID = remote.ID
				remote = tail
			}
			chunk, truncated, current = remote.Output, remote.OutputTruncated, remote.Progress
			offset += utf8.RuneCountInString(chunk)
			done = remote.Status != TaskStatusRunning
			refresh = true
		}
		if current != progress {
			if emit("progress", current) != nil {
				return
			}
			progress = current
		}
		if len(chunk) > 0 && emit("output", chunk) != nil {
			return
		}
		if done {
			_ = emit("end", map[string]bool{"output_truncated": truncated})
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-finished:
			done = true
		case <-heartbeat.C:
			if emit("heartbeat", nil) != nil {
				return
			}
		case <-ticker.C:
		}
	}
}
