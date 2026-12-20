package worker

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RunInfo 描述正在执行的任务。
type RunInfo struct {
	Progress      int       `json:"progress"`
	StopRequested bool      `json:"stop_requested"`
	RetryOf       string    `json:"retry_of,omitempty"`
	RetryOfID     uint64    `json:"retry_of_id,omitempty"`
	SessionID     string    `json:"session_id,omitempty"`
	InstanceID    string    `json:"instance_id"`
	HostName      string    `json:"hostname"`
	RetryCount    int       `json:"retry_count"`
	RunID         string    `json:"run_id"`
	Task          string    `json:"task"`
	Trigger       string    `json:"trigger"`
	StartAt       time.Time `json:"start_at"`
}

// 调用时持有 Scheduler.mu，进度由业务 goroutine 独立更新。
func (r *activeRun) info() RunInfo {
	info := r.RunInfo
	if r.output != nil {
		info.Progress = int(r.output.progress.Load())
	}
	return info
}

type activeRun struct {
	RunInfo
	ctx       context.Context
	cancel    context.CancelFunc
	output    *taskOutput
	done      chan struct{}
	slot      int64
	logID     uint64
	completed bool // guarded by Scheduler.mu
}

// StopRun 请求取消指定执行。任务应检查 ctx.Done() 并主动返回。
func (s *Scheduler) StopRun(id string) error {
	return s.StopRunContext(context.Background(), id)
}

func (s *Scheduler) executeRun(r *activeRun, task TaskConfig, cmd Command) (status, msg string) {
	defer func() {
		if v := recover(); v != nil {
			status, msg = TaskStatusPanic, fmt.Sprint(v)
			s.logger.Error("cron task panic", zap.String("task", r.Task), zap.Any("panic", v), zap.ByteString("stack", debug.Stack()))
		}
	}()
	ctx := r.ctx
	if task.Distributed {
		store := s.getStore()
		acquired, err := store.claim(ctx, r, task.Spec)
		if err != nil {
			if ctx.Err() != nil {
				return runResult(ctx, ctx.Err())
			}
			s.logger.Error("task lease unavailable", zap.String("task", r.Task), zap.Error(err))
			return TaskStatusFailed, err.Error()
		}
		if !acquired {
			return TaskStatusSkipped, "lease busy, duplicate trigger or stale settings"
		}
		// 即使任务忽略取消，也续租到实际返回，防止旧任务还在处理数据。
		finish := make(chan struct{})
		renewed := make(chan error, 1)
		go func() { renewed <- store.renewUntilDone(r, finish) }()
		defer func() {
			close(finish)
			if err := <-renewed; err != nil {
				s.logger.Error("task lease lost", zap.String("task", r.Task), zap.Error(err))
				if status != TaskStatusPanic {
					status, msg = TaskStatusFailed, err.Error()
				}
			}
			releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := store.release(releaseCtx, r); err != nil {
				s.logger.Error("release task lease", zap.Error(err))
			}
		}()
	}
	if store := s.getStore(); store != nil {
		if err := s.beginLog(store, r); err != nil {
			s.logger.Error("create running log failed", zap.Error(err))
			if s.config.StoreFailurePolicy != "memory" {
				return runResult(ctx, err)
			}
		} else {
			finish := make(chan struct{})
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				s.heartbeat(store, r, finish)
			}()
			defer func() { close(finish); <-stopped }()
		}
	}
	return s.runAttempts(r, task, cmd)
}

func runResult(ctx context.Context, err error) (string, string) {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return TaskStatusTimeout, context.DeadlineExceeded.Error()
	case ctx.Err() != nil, errors.Is(err, context.Canceled):
		return TaskStatusCancelled, context.Canceled.Error()
	case err != nil:
		return TaskStatusFailed, err.Error()
	default:
		return TaskStatusSuccess, ""
	}
}

// 分布式 @every 使用统一时间边界，避免各进程按各自的启动时刻计时。
type alignedInterval time.Duration

func (interval alignedInterval) Next(t time.Time) time.Time {
	d := time.Duration(interval)
	return t.Truncate(d).Add(d)
}

const leaseSeconds = 30

type taskLease struct {
	Task      string `gorm:"primaryKey"`
	OwnerID   string
	ExpiresAt int64
	LastSlot  int64
	LastStart int64
}

// 统一使用数据库时间，避免实例时钟偏差导致租约过早失效。
func (t *taskStore) epoch() string {
	switch t.db.Dialector.Name() {
	case "mysql":
		return "UNIX_TIMESTAMP()"
	case "postgres":
		return "FLOOR(EXTRACT(EPOCH FROM clock_timestamp()))::bigint"
	default:
		return "CAST(strftime('%s','now') AS INTEGER)"
	}
}

func (t *taskStore) claim(ctx context.Context, r *activeRun, spec string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	db := t.db.WithContext(ctx)
	if err := db.Table(t.leaseTable).Clauses(clause.OnConflict{DoNothing: true}).Create(&taskLease{Task: r.Task}).Error; err != nil {
		return false, err
	}
	now := t.epoch()
	q := db.Table(t.leaseTable).Where("task = ? AND expires_at <= "+now, r.Task)
	values := map[string]any{"owner_id": r.RunID, "expires_at": gorm.Expr(now+" + ?", leaseSeconds)}
	if r.Trigger != TaskTriggerManual {
		state := db.Table(t.stateTable).Select("1").Where("task = ? AND enabled = 1 AND spec = ? AND distributed = ?", r.Task, spec, true)
		q = q.Where("EXISTS (?)", state)
	}
	switch r.Trigger {
	case TaskTriggerCron:
		q = q.Where("last_slot < ?", r.slot)
		values["last_slot"] = r.slot
	case TaskTriggerImmediately:
		q = q.Where("last_start <= "+now+" - ?", leaseSeconds)
		values["last_start"] = gorm.Expr(now)
	}
	result := q.Updates(values)
	return result.RowsAffected == 1, result.Error
}

func (t *taskStore) renew(ctx context.Context, r *activeRun) error {
	now := t.epoch()
	result := t.db.WithContext(ctx).Table(t.leaseTable).
		Where("task = ? AND owner_id = ? AND expires_at > "+now, r.Task, r.RunID).
		Update("expires_at", gorm.Expr(now+" + ?", leaseSeconds))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("task lease expired or changed owner")
	}
	return nil
}

func (t *taskStore) renewUntilDone(r *activeRun, done <-chan struct{}) error {
	ticker := time.NewTicker(leaseSeconds * time.Second / 3)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return nil
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := t.renew(ctx, r)
			cancel()
			if err != nil {
				r.cancel()
				return err
			}
		}
	}
}

func (t *taskStore) release(ctx context.Context, r *activeRun) error {
	return t.db.WithContext(ctx).Table(t.leaseTable).
		Where("task = ? AND owner_id = ?", r.Task, r.RunID).
		Updates(map[string]any{"expires_at": 0, "owner_id": ""}).Error
}
