package worker

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

func (log TaskLog) runInfo() RunInfo {
	return RunInfo{RunID: log.RunID, SessionID: log.SessionID, InstanceID: log.InstanceID, HostName: log.HostName,
		Task: log.Task, StartAt: time.Unix(log.StartAt, 0), Trigger: log.Trigger, RetryCount: log.RetryCount,
		Progress: log.Progress, StopRequested: log.StopRequested, RetryOf: log.RetryOf, RetryOfID: log.RetryOfID}
}

// Running 合并本机即时状态和其他会话的运行记录，筛选条件为空表示全部。
func (s *Scheduler) Running(ctx context.Context, task, instanceID string) ([]RunInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	list := []RunInfo{}
	if t := s.getStore(); t != nil {
		q := t.db.WithContext(ctx).Table(t.logTable).Where("status = ? AND heartbeat_at > "+t.epoch()+" - ?", TaskStatusRunning, staleSeconds).
			Where("(session_id IS NULL OR session_id <> ?)", s.sessionID)
		if task != "" {
			q = q.Where("task = ?", task)
		}
		if instanceID != "" {
			q = q.Where("instance_id = ?", instanceID)
		}
		var logs []TaskLog
		if err := q.Omit("output", "error").Find(&logs).Error; err != nil {
			return nil, err
		}
		for _, log := range logs {
			list = append(list, log.runInfo())
		}
	}
	s.mu.Lock()
	for _, run := range s.active {
		if (task == "" || run.Task == task) && (instanceID == "" || run.InstanceID == instanceID) {
			list = append(list, run.info())
		}
	}
	s.mu.Unlock()
	sort.Slice(list, func(i, j int) bool {
		if list[i].StartAt.Equal(list[j].StartAt) {
			return list[i].RunID < list[j].RunID
		}
		return list[i].StartAt.After(list[j].StartAt)
	})
	return list, nil
}

// RetryRun 根据失败记录发起一次新的手动触发，继续应用当前权限、调度配置和租约。
func (s *Scheduler) RetryRun(ctx context.Context, runID string) (string, error) {
	return s.retryLog(ctx, runID, 0)
}

// RetryLog 通过日志主键重试，兼容旧版没有 run_id 的记录。
func (s *Scheduler) RetryLog(ctx context.Context, id uint64) (string, error) {
	return s.retryLog(ctx, "", id)
}

func (s *Scheduler) retryLog(ctx context.Context, runID string, id uint64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if (id == 0) == (runID == "") {
		return "", errors.New("specify either run_id or id")
	}
	var parent TaskLog
	if t := s.getStore(); t != nil {
		q := t.db.WithContext(ctx).Table(t.logTable).Select("id, run_id, task, status")
		if id != 0 {
			q = q.Where("id = ?", id)
		} else {
			q = q.Where("run_id = ?", runID)
		}
		result := q.Limit(1).Find(&parent)
		if result.Error != nil {
			return "", fmt.Errorf("%w: %w", errTaskStore, result.Error)
		}
		if result.RowsAffected == 0 {
			return "", errRunNotFound
		}
	} else if runID != "" {
		s.mu.Lock()
		for _, last := range s.lastResults {
			if last.RunID == runID {
				parent = *last
				break
			}
		}
		s.mu.Unlock()
	}
	if parent.Task == "" {
		return "", errRunNotFound
	}
	switch parent.Status {
	case TaskStatusFailed, TaskStatusTimeout, TaskStatusPanic, TaskStatusInterrupted:
	default:
		return "", errors.New("only failed, timeout, panic or interrupted runs can be retried")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.startRun(parent.Task, TaskTriggerManual, nil, true, &parent)
}
