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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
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
	writeOK(w, s.Tasks())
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
		Task:   strings.TrimSpace(r.URL.Query().Get("task")),
		Status: strings.TrimSpace(r.URL.Query().Get("status")),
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
	if err := s.UpdateTask(ctx, req.Task, TaskUpdate{Enabled: req.Enabled}); err != nil {
		writeTaskUpdateError(w, err)
		return
	}
	writeOK(w, map[string]any{"task": req.Task, "enabled": *req.Enabled})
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
		Task string `json:"task"`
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
	if err := s.UpdateTask(ctx, req.Task, req.TaskUpdate); err != nil {
		writeTaskUpdateError(w, err)
		return
	}
	writeOK(w, map[string]any{"task": req.Task})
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

// handleTaskRun POST /worker/tasks/run 手动触发任意已注册命令一次（异步）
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
	if err := s.RunOnce(req.Task); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeOK(w, map[string]any{"task": req.Task, "triggered": true})
}

// RegisterGovernorHandlers registers worker management routes on the governor's mux.
func RegisterGovernorHandlers(register func(string, http.HandlerFunc)) {
	register("/worker/tasks", handleTasks)
	register("/worker/logs", handleLogs)
	register("/worker/tasks/enable", handleTaskEnable)
	register("/worker/tasks/update", handleTaskUpdate)
	register("/worker/tasks/run", handleTaskRun)
}
