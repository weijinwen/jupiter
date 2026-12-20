package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

func manage(method string, handler func(*Scheduler, context.Context, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s := currentScheduler(w)
		if s == nil {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		handler(s, ctx, w, r)
	}
}

func taskDetail(s *Scheduler, ctx context.Context, w http.ResponseWriter, r *http.Request) {
	task := strings.TrimSpace(r.URL.Query().Get("task"))
	if task == "" {
		writeError(w, 400, "task is required")
		return
	}
	info, ok := s.Task(task)
	if !ok {
		writeError(w, 404, "task not found")
		return
	}
	runs, err := s.Running(ctx, task, "")
	if err != nil {
		writeError(w, 500, "task runs query failed")
		return
	}
	info.Runs = runs
	if len(runs) > 0 && info.State != "unavailable" {
		info.State = "running"
	}
	include := r.URL.Query().Get("includeOutput") == "true"
	if t := s.getStore(); t != nil {
		var last TaskLog
		q := t.db.WithContext(ctx).Table(t.logTable).Where("task = ?", task)
		if !include {
			q = q.Omit("output")
		}
		res := q.Order("id DESC").Limit(1).Find(&last)
		if res.Error != nil {
			writeError(w, 500, "last task log lookup failed")
			return
		}
		if res.RowsAffected > 0 {
			if info.LastRun != nil && info.LastRun.RunID == last.RunID && last.Status == TaskStatusRunning {
				last.Progress = info.LastRun.Progress
				last.StopRequested = last.StopRequested || info.LastRun.StopRequested
			}
			info.LastRun = &last
		}
	}
	if info.LastRun != nil && !include {
		info.LastRun.Output = ""
	}
	writeOK(w, info)
}

func runningTasks(s *Scheduler, ctx context.Context, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	list, err := s.Running(ctx, strings.TrimSpace(q.Get("task")), strings.TrimSpace(q.Get("instance_id")))
	if err != nil {
		writeError(w, 500, "running tasks query failed")
		return
	}
	writeOK(w, list)
}

func listInstances(s *Scheduler, ctx context.Context, w http.ResponseWriter, r *http.Request) {
	list, err := s.Instances(ctx)
	if err != nil {
		writeError(w, 500, "instances query failed")
		return
	}
	writeOK(w, list)
}

func retryTask(s *Scheduler, ctx context.Context, w http.ResponseWriter, r *http.Request) {
	var req struct {
		RunID string `json:"run_id"`
		ID    uint64 `json:"id"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	req.RunID = strings.TrimSpace(req.RunID)
	id, err := s.retryLog(ctx, req.RunID, req.ID)
	switch {
	case errors.Is(err, errRunNotFound):
		writeError(w, 404, "run not found")
	case errors.Is(err, errTaskStore):
		writeError(w, 503, "worker store unavailable")
	case err != nil:
		writeError(w, 400, err.Error())
	default:
		writeOK(w, map[string]any{"run_id": id, "triggered": true, "instance_id": s.InstanceID(), "hostname": s.HostName()})
	}
}
