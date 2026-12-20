package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	heartbeatInterval = 10 * time.Second
	staleSeconds      = 60
)

// beginLog 在调用业务代码前创建一条记录。ID 仅由执行 goroutine 写入。
func (s *Scheduler) beginLog(store *taskStore, r *activeRun) error {
	ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
	defer cancel()
	entry := TaskLog{
		RunID: r.RunID, InstanceID: cmp.Or(r.InstanceID, s.config.InstanceID), HostName: cmp.Or(r.HostName, s.config.HostName),
		Task: r.Task, Trigger: r.Trigger, Status: TaskStatusRunning,
		StartAt: r.StartAt.Unix(), CreateAt: r.StartAt.Unix(),
	}
	if err := store.db.WithContext(ctx).Raw("SELECT " + store.epoch()).Scan(&entry.HeartbeatAt).Error; err != nil {
		return err
	}
	snapshot := entry
	s.mu.Lock()
	s.lastResults[r.Task] = &snapshot
	s.mu.Unlock()
	if err := store.AppendLog(ctx, &entry); err != nil {
		return fmt.Errorf("create running log: %w", err)
	}
	r.logID = entry.ID
	s.mu.Lock()
	if s.lastResults[r.Task] == &snapshot {
		s.lastResults[r.Task] = &entry
	}
	s.mu.Unlock()
	return nil
}

func (t *taskStore) runningLog(ctx context.Context, id uint64, runID string) *gorm.DB {
	return t.db.WithContext(ctx).Table(t.logTable).Where("id = ? AND run_id = ? AND status = ?", id, runID, TaskStatusRunning)
}

func (t *taskStore) updateRetries(ctx context.Context, r *activeRun, attempt int) error {
	res := t.runningLog(ctx, r.logID, r.RunID).Update("retry_count", attempt)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errors.New("run no longer active during retry")
	}
	return nil
}

func (t *taskStore) refreshHeartbeat(ctx context.Context, r *activeRun) (bool, error) {
	res := t.runningLog(ctx, r.logID, r.RunID).Update("heartbeat_at", gorm.Expr(t.epoch()))
	return res.RowsAffected == 1, res.Error
}

// 保持心跳直到任务真正返回，即使它暂时未响应取消信号。
func (s *Scheduler) heartbeat(store *taskStore, r *activeRun, finish <-chan struct{}) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-finish:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			active, err := store.refreshHeartbeat(ctx, r)
			cancel()
			if err != nil {
				s.logger.Error("worker heartbeat failed", zap.Error(err), zap.String("run_id", r.RunID))
			} else if !active {
				r.cancel()
				return
			}
		}
	}
}

// recordLog 只有未开始执行的触发（例如并发跳过）或创建记录失败才直接插入终态。
func (s *Scheduler) recordLog(r *activeRun, status, msg string) TaskLog {
	end := time.Now()
	entry := TaskLog{
		ID: r.logID, RunID: r.RunID, InstanceID: cmp.Or(r.InstanceID, s.config.InstanceID), HostName: cmp.Or(r.HostName, s.config.HostName),
		Task: r.Task, Trigger: r.Trigger, Status: status,
		StartAt: r.StartAt.Unix(), EndAt: end.Unix(), CreateAt: r.StartAt.Unix(),
		DurationMs: end.Sub(r.StartAt).Milliseconds(), Error: msg, RetryCount: r.RetryCount,
	}
	if r.output != nil {
		entry.Output, entry.OutputTruncated = r.output.snapshot(0)
	}
	if store := s.getStore(); store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		if r.logID == 0 {
			err = store.AppendLog(ctx, &entry)
		} else {
			fields := map[string]any{
				"status": status, "duration_ms": entry.DurationMs, "end_at": entry.EndAt, "error": msg,
				"output": entry.Output, "output_truncated": entry.OutputTruncated, "retry_count": entry.RetryCount,
				"heartbeat_at": 0,
			}
			res := store.runningLog(ctx, r.logID, r.RunID).Updates(fields)
			if res.Error != nil && ctx.Err() == nil && (entry.Output != "" || msg != "") {
				// 正文可能超过数据库限制或包含非法字符。优先保留终态，避免误报中断。
				s.logger.Warn("retry worker result without details", zap.String("run_id", r.RunID), zap.Error(res.Error))
				delete(fields, "output")
				fields["output_truncated"] = entry.OutputTruncated || entry.Output != ""
				if msg != "" {
					fields["error"] = "worker error details unavailable"
				}
				res = store.runningLog(ctx, r.logID, r.RunID).Updates(fields)
			}
			err = res.Error
			if err == nil && res.RowsAffected == 0 {
				// 其他实例已确认中断时，迟到的完成事件不能覆盖它或重复告警。
				entry.Status = TaskStatusInterrupted
				entry.Error = "run no longer active at completion"
				s.mu.Lock()
				s.lastResults[r.Task] = &entry
				s.mu.Unlock()
				return TaskLog{}
			}
		}
		if err != nil {
			s.logger.Error("write worker task result failed", zap.String("run_id", r.RunID), zap.Error(err))
		}
	}
	s.mu.Lock()
	s.lastResults[r.Task] = &entry
	if s.store == nil {
		r.completed = true
		statsFor(s.memoryStats, r.Task).add(status, 1, entry.DurationMs, int64(r.RetryCount))
	}
	s.mu.Unlock()
	return entry
}

func (s *Scheduler) monitorInterrupted(ctx context.Context, store *taskStore) {
	defer s.wg.Done()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.recoverInterrupted(ctx, store); err != nil && ctx.Err() == nil {
			s.logger.Error("recover interrupted worker runs", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// 所有实例共享数据库时钟。查询和更新都检查心跳过期条件，只有成功改写的一方告警。
func (s *Scheduler) recoverInterrupted(ctx context.Context, store *taskStore) error {
	stale := "heartbeat_at > 0 AND heartbeat_at <= " + store.epoch() + " - ?"
	for {
		var logs []TaskLog
		query := store.db.WithContext(ctx).Table(store.logTable)
		if err := query.Where("status = ?", TaskStatusRunning).Where(stale, staleSeconds).
			Order("id").Limit(100).Find(&logs).Error; err != nil {
			return err
		}
		for _, log := range logs {
			log.Status = TaskStatusInterrupted
			log.EndAt = log.HeartbeatAt
			log.DurationMs = max(int64(0), log.EndAt-log.StartAt) * 1000
			log.Error = "worker heartbeat expired"
			res := store.runningLog(ctx, log.ID, log.RunID).Where(stale, staleSeconds).
				Updates(map[string]any{"status": log.Status, "end_at": log.EndAt, "duration_ms": log.DurationMs, "error": log.Error})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 1 {
				s.notifyFailure(log)
			}
		}
		if len(logs) < 100 {
			return nil
		}
	}
}
