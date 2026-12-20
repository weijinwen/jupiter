package worker

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"go.uber.org/zap"
)

func (c TaskConfig) withRetryDefaults() TaskConfig {
	if c.RetryInterval == 0 {
		c.RetryInterval = time.Second
	}
	if c.RetryBackoff == 0 {
		c.RetryBackoff = 2
	}
	if c.RetryMaxInterval == 0 {
		c.RetryMaxInterval = max(c.RetryInterval, time.Minute)
	}
	return c
}

func (c TaskConfig) validatePolicy() error {
	if c.Timeout < 0 {
		return errors.New("timeout must be non-negative")
	}
	if c.Retry < 0 || c.RetryInterval <= 0 || c.RetryMaxInterval < c.RetryInterval ||
		c.RetryBackoff < 1 || math.IsNaN(c.RetryBackoff) || math.IsInf(c.RetryBackoff, 0) {
		return errors.New("invalid retry policy: require retry >= 0, 0 < retryInterval <= retryMaxInterval and retryBackoff >= 1")
	}
	return nil
}

func (c TaskConfig) nextDelay(delay time.Duration) time.Duration {
	next := float64(delay) * c.RetryBackoff
	if next >= float64(c.RetryMaxInterval) {
		return c.RetryMaxInterval
	}
	return time.Duration(next)
}

// 每次尝试单独计时，退避期间仍持有任务租约与并发名额。
func (s *Scheduler) runAttempts(r *activeRun, task TaskConfig, cmd Command) (string, string) {
	delay := task.RetryInterval
	for attempt := 0; ; attempt++ {
		if err := r.ctx.Err(); err != nil {
			return runResult(r.ctx, err)
		}
		if attempt > 0 {
			if r.logID != 0 {
				ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
				err := s.getStore().updateRetries(ctx, r, attempt)
				cancel()
				if err != nil {
					if errors.Is(err, context.Canceled) && r.ctx.Err() == nil {
						s.cancelLocal(r.RunID)
					}
					return runResult(r.ctx, err)
				}
			}
			// 只有即将进入业务代码时才计数，写库失败或等待期间取消不算重试。
			if err := r.ctx.Err(); err != nil {
				return runResult(r.ctx, err)
			}
			s.mu.Lock()
			r.RetryCount = attempt
			if last := s.lastResults[r.Task]; last != nil && last.RunID == r.RunID {
				last.RetryCount = attempt
			}
			s.mu.Unlock()
		}
		status, msg := runAttempt(r.ctx, task.Timeout, r.Task, cmd)
		if attempt >= task.Retry || (status != TaskStatusFailed && status != TaskStatusTimeout) {
			return status, msg
		}
		s.logger.Warn("worker retry scheduled", zap.String("task", r.Task), zap.String("run_id", r.RunID),
			zap.Int("retry", attempt+1), zap.Duration("delay", delay), zap.String("reason", msg))
		select {
		case <-r.ctx.Done():
			return runResult(r.ctx, r.ctx.Err())
		case <-time.After(delay):
		}
		delay = task.nextDelay(delay)
	}
}

func runAttempt(ctx context.Context, timeout time.Duration, name string, cmd Command) (string, string) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	err := executeCommand(ctx, name, cmd)
	return runResult(ctx, err)
}

// FailureHandler 在一次执行最终失败、超时、panic 或检测到中断后接收日志副本。
// 回调应遵守 ctx 的截止时间，并能安全地被不同任务并行调用。
type FailureHandler func(ctx context.Context, log TaskLog)

var defaultFailure struct {
	sync.RWMutex
	handler FailureHandler
}

// SetFailureHandler 设置应用默认告警回调。传入 nil 可清除。
func SetFailureHandler(fn FailureHandler) {
	defaultFailure.Lock()
	defaultFailure.handler = fn
	defaultFailure.Unlock()
}

// SetFailureHandler 为当前调度器指定告警回调，nil 表示沿用应用默认值。
func (s *Scheduler) SetFailureHandler(fn FailureHandler) {
	s.mu.Lock()
	s.onFailure = fn
	s.mu.Unlock()
}

func (s *Scheduler) notifyFailure(log TaskLog) {
	switch log.Status {
	case TaskStatusFailed, TaskStatusPanic, TaskStatusTimeout, TaskStatusInterrupted:
	default:
		return
	}
	s.mu.Lock()
	fn := s.onFailure
	s.mu.Unlock()
	if fn == nil {
		defaultFailure.RLock()
		fn = defaultFailure.handler
		defaultFailure.RUnlock()
	}
	if fn == nil {
		return
	}
	defer func() {
		if v := recover(); v != nil {
			s.logger.Error("worker failure handler panic", zap.Any("panic", v), zap.String("run_id", log.RunID))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fn(ctx, log)
}
