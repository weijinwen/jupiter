package worker

import (
	"context"
	"errors"
	"sort"
)

// TaskStats 每次触发计一次。成功率和平均耗时只统计已完成的成功或失败执行。
type TaskStats struct {
	Task              string  `json:"task"`
	Total             int64   `json:"total"`
	Running           int64   `json:"running"`
	Success           int64   `json:"success"`
	Failed            int64   `json:"failed"`
	Panic             int64   `json:"panic"`
	Timeout           int64   `json:"timeout"`
	Interrupted       int64   `json:"interrupted"`
	Skipped           int64   `json:"skipped"`
	Cancelled         int64   `json:"cancelled"`
	Retries           int64   `json:"retries"`
	SuccessRate       float64 `json:"success_rate"`
	AverageDurationMs float64 `json:"average_duration_ms"`
	elapsed           int64
}

func statsFor(all map[string]*TaskStats, name string) *TaskStats {
	if all[name] == nil {
		all[name] = &TaskStats{Task: name}
	}
	return all[name]
}

func (st *TaskStats) add(status string, count, duration, retries int64) {
	st.Total += count
	st.Retries += retries
	switch status {
	case TaskStatusRunning:
		st.Running += count
		return
	case TaskStatusSkipped:
		st.Skipped += count
		return
	case TaskStatusCancelled:
		st.Cancelled += count
		return
	case TaskStatusSuccess:
		st.Success += count
	case TaskStatusPanic:
		st.Panic += count
		st.Failed += count
	case TaskStatusTimeout:
		st.Timeout += count
		st.Failed += count
	case TaskStatusInterrupted:
		st.Interrupted += count
		st.Failed += count
	case TaskStatusFailed:
		st.Failed += count
	default:
		return
	}
	st.elapsed += duration
	completed := float64(st.Success + st.Failed)
	st.SuccessRate = 100 * float64(st.Success) / completed
	st.AverageDurationMs = float64(st.elapsed) / completed
}

// Stats 按任务聚合。start、end 为含边界 Unix 秒，0 表示不限制。
func (s *Scheduler) Stats(ctx context.Context, task string, start, end int64) ([]TaskStats, error) {
	if start < 0 || end < 0 || (end > 0 && end < start) {
		return nil, errors.New("invalid time range")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	all := make(map[string]*TaskStats)
	if store := s.getStore(); store != nil {
		type bucket struct {
			Task, Status         string
			N, Duration, Retries int64
		}
		var rows []bucket
		db := store.db.WithContext(ctx).Table(store.logTable)
		if task != "" {
			db = db.Where("task = ?", task)
		}
		if start > 0 {
			db = db.Where("start_at >= ?", start)
		}
		if end > 0 {
			db = db.Where("start_at <= ?", end)
		}
		if err := db.Select("task, status, COUNT(*) AS n, SUM(duration_ms) AS duration, SUM(retry_count) AS retries").
			Group("task, status").Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			statsFor(all, row.Task).add(row.Status, row.N, row.Duration, row.Retries)
		}
	} else {
		if start != 0 || end != 0 {
			return nil, errors.New("time filters require a task store")
		}
		s.mu.Lock()
		for name, st := range s.memoryStats {
			if task == "" || name == task {
				snapshot := *st
				all[name] = &snapshot
			}
		}
		for _, r := range s.active {
			if (task == "" || r.Task == task) && !r.completed {
				statsFor(all, r.Task).add(TaskStatusRunning, 1, 0, int64(r.RetryCount))
			}
		}
		s.mu.Unlock()
	}
	out := make([]TaskStats, 0, len(all))
	for _, stats := range all {
		out = append(out, *stats)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Task < out[j].Task })
	return out, nil
}
