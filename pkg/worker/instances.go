package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const instanceStaleSeconds = 30

// InstanceInfo 代表一次调度器启动。同名实例重启后具有不同的 SessionID。
type InstanceInfo struct {
	SessionID   string `json:"session_id" gorm:"column:session_id"`
	InstanceID  string `json:"instance_id" gorm:"column:instance_id"`
	HostName    string `json:"hostname" gorm:"column:hostname"`
	StartedAt   int64  `json:"started_at"`
	HeartbeatAt int64  `json:"heartbeat_at"`
	StoppedAt   int64  `json:"stopped_at,omitempty"`
	Online      bool   `json:"online" gorm:"-"`
	Current     bool   `json:"current" gorm:"-"`
}

func (s *Scheduler) registerInstance(ctx context.Context, t *taskStore) error {
	now := gorm.Expr(t.epoch())
	fields := map[string]any{"session_id": s.sessionID, "instance_id": s.InstanceID(), "hostname": s.HostName(), "started_at": now, "heartbeat_at": now, "stopped_at": 0}
	conflict := clause.OnConflict{Columns: []clause.Column{{Name: "session_id"}}, DoUpdates: clause.Assignments(map[string]any{"heartbeat_at": now, "stopped_at": 0})}
	return t.db.WithContext(ctx).Table(t.instanceTable).Clauses(conflict).Create(fields).Error
}

func (s *Scheduler) markStopped(t *taskStore) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := t.db.WithContext(ctx).Table(t.instanceTable).Where("session_id = ?", s.sessionID).Update("stopped_at", gorm.Expr(t.epoch())).Error; err != nil {
		s.logger.Warn("mark worker instance stopped", zap.Error(err))
	}
}

// Instances 查询共享存储中的调度会话，无存储时仅返回本机。
func (s *Scheduler) Instances(ctx context.Context) ([]InstanceInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t := s.getStore()
	if t == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.started {
			return []InstanceInfo{}, nil
		}
		return []InstanceInfo{{SessionID: s.sessionID, InstanceID: s.InstanceID(), HostName: s.HostName(), StartedAt: s.startedAt, HeartbeatAt: time.Now().Unix(), Online: !s.stopped, Current: true}}, nil
	}
	var now int64
	if err := t.db.WithContext(ctx).Raw("SELECT " + t.epoch()).Row().Scan(&now); err != nil {
		return nil, err
	}
	list := []InstanceInfo{}
	if err := t.db.WithContext(ctx).Table(t.instanceTable).Order("started_at DESC, session_id").Find(&list).Error; err != nil {
		return nil, err
	}
	for i := range list {
		list[i].Online = list[i].StoppedAt == 0 && list[i].HeartbeatAt > now-instanceStaleSeconds
		list[i].Current = list[i].SessionID == s.sessionID
	}
	return list, nil
}

// 每个实例只轮询自己的停止请求，避免为每个运行中的任务单独查询。
func (s *Scheduler) monitorInstance(ctx context.Context, t *taskStore) {
	defer s.wg.Done()
	defer s.markStopped(t)
	pulse := time.NewTicker(heartbeatInterval)
	defer pulse.Stop()
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	cleanup := time.NewTicker(time.Hour)
	defer cleanup.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-pulse.C:
			op, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := s.registerInstance(op, t)
			cancel()
			if err != nil && ctx.Err() == nil {
				s.logger.Warn("worker instance heartbeat failed", zap.Error(err))
			}
		case <-poll.C:
			op, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := s.pollStops(op, t)
			cancel()
			if err != nil && ctx.Err() == nil {
				s.logger.Warn("worker stop poll failed", zap.Error(err))
			}
		case <-cleanup.C:
			op, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := t.db.WithContext(op).Table(t.instanceTable).Where("heartbeat_at < "+t.epoch()+" - ?", 7*86400).Delete(&InstanceInfo{}).Error
			cancel()
			if err != nil && ctx.Err() == nil {
				s.logger.Warn("clean stale worker instances", zap.Error(err))
			}
		}
	}
}

func (s *Scheduler) pollStops(ctx context.Context, t *taskStore) error {
	s.mu.Lock()
	idle := len(s.active) == 0
	s.mu.Unlock()
	if idle {
		return nil
	}
	var ids []string
	if err := t.db.WithContext(ctx).Table(t.logTable).Where("session_id = ? AND status = ? AND stop_requested = ?", s.sessionID, TaskStatusRunning, true).Pluck("run_id", &ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		s.cancelLocal(id)
	}
	return nil
}

func (s *Scheduler) cancelLocal(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.active[id]
	if run == nil {
		return false
	}
	run.StopRequested = true
	run.cancel()
	return true
}

var errRunNotFound = errors.New("worker run not found")

// StopRunContext 本机直接取消，其他实例通过执行记录投递停止请求。成功仅表示已受理。
func (s *Scheduler) StopRunContext(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == "" {
		return errRunNotFound
	}
	if s.cancelLocal(id) {
		return nil
	}
	t := s.getStore()
	if t == nil {
		return errRunNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	q := func() *gorm.DB {
		// 调度器的停止请求轮询可能已经退出，此时执行记录的心跳仍然有效。
		online := t.db.WithContext(ctx).Table(t.instanceTable).Select("session_id").
			Where("stopped_at = 0 AND heartbeat_at > "+t.epoch()+" - ?", instanceStaleSeconds)
		return t.db.WithContext(ctx).Table(t.logTable).
			Where("run_id = ? AND status = ? AND session_id <> '' AND session_id <> ?", id, TaskStatusRunning, s.sessionID).
			Where("session_id IN (?)", online).
			Where("heartbeat_at > "+t.epoch()+" - ?", staleSeconds)
	}
	res := q().Update("stop_requested", true)
	if res.Error != nil {
		return fmt.Errorf("%w: %w", errTaskStore, res.Error)
	}
	if res.RowsAffected == 0 {
		// MySQL 重复设置相同值可能报告零行变更。
		var n int64
		if err := q().Where("stop_requested = ?", true).Count(&n).Error; err != nil {
			return fmt.Errorf("%w: %w", errTaskStore, err)
		}
		if n == 0 {
			return errRunNotFound
		}
	}
	return nil
}
