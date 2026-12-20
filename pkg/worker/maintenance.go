package worker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"go.uber.org/zap"
)

func (s *Scheduler) prepareStore(tasks map[string]TaskConfig, commands map[string]struct{}) error {
	if err := s.config.validateSchemaMode(); err != nil {
		return err
	}
	policy := s.config.StoreFailurePolicy
	switch policy {
	case "", "stop", "memory", "retry":
	default:
		return fmt.Errorf("invalid storeFailurePolicy: %q", policy)
	}
	distributed := false
	for _, task := range tasks {
		distributed = distributed || task.Distributed
	}
	if distributed && (s.config.Store == "" || policy == "memory") {
		return errors.New("distributed tasks require store and cannot fall back to memory")
	}
	if s.config.Store == "" {
		return nil
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
			s.storeTried = false
		}
		var store *taskStore
		store, err = s.initStore()
		if err == nil {
			merged := maps.Clone(tasks)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err = store.syncTasks(ctx, merged, commands)
			if err == nil {
				for _, task := range merged {
					if task.Distributed && policy == "memory" {
						cancel()
						s.mu.Lock()
						s.store = nil
						s.mu.Unlock()
						s.storeTried = false
						return errors.New("distributed tasks require store and cannot fall back to memory")
					}
				}
				err = s.registerInstance(ctx, store)
			}
			cancel()
			if err == nil {
				maps.Copy(tasks, merged)
				return nil
			}
			s.mu.Lock()
			s.store = nil
			s.mu.Unlock()
		}
		if policy != "retry" {
			break
		}
	}
	if policy == "memory" {
		s.storeTried = true
		s.logger.Warn("worker store unavailable, using memory settings", zap.Error(err))
		return nil
	}
	s.storeTried = false
	return fmt.Errorf("sync worker task settings: %w", err)
}

func (s *Scheduler) maintain(ctx context.Context, store *taskStore) {
	defer s.wg.Done()
	syncTicker := time.NewTicker(s.config.SyncInterval)
	defer syncTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-syncTicker.C:
			if err := s.reload(ctx, store); err != nil && ctx.Err() == nil {
				s.logger.Error("sync worker settings failed", zap.Error(err))
			}
		}
	}
}

func (s *Scheduler) cleanup(ctx context.Context, store *taskStore) {
	defer s.wg.Done()
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		cutoff := time.Now().AddDate(0, 0, -s.config.LogRetentionDays)
		if _, err := store.CleanupLogs(ctx, cutoff.Unix()); err != nil && ctx.Err() == nil {
			s.logger.Error("cleanup worker logs failed", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// 与管理接口串行，避免本机的旧快照覆盖较新的管理修改。
func (s *Scheduler) reload(ctx context.Context, store *taskStore) error {
	s.controlMu.Lock()
	defer s.controlMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	defaults := s.mergeTasks()
	var states []TaskState
	err := store.db.WithContext(ctx).Table(store.stateTable).Find(&states).Error
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil
	}
	s.storeUnavailable = err != nil && s.config.StoreFailurePolicy != "memory"
	if err != nil {
		return err
	}
	parser := s.newParser()
	for _, state := range states {
		name := state.Task
		current, ok := s.settings[name]
		if !ok {
			continue
		}
		// 清除动态覆盖后应回到本实例默认值，不能沿用旧的动态值。
		if def, hasDef := defaults[name]; hasDef {
			current.Timeout = def.Timeout
			current.DisplayName = def.DisplayName
			current.Description = def.Description
			current.Group = def.Group
		} else {
			current.Timeout = s.config.Tasks[name].Timeout
		}
		next := state.apply(current)
		if next.Distributed && s.config.StoreFailurePolicy == "memory" {
			s.logger.Error("distributed task cannot run with memory storeFailurePolicy", zap.String("task", name))
			s.detachTaskLocked(name)
			continue
		}
		s.settings[name] = next
		if !next.enabled() || next.Spec != current.Spec || next.Distributed != current.Distributed {
			s.detachTaskLocked(name)
		}
		if next.enabled() && s.entries[name] == nil {
			schedule, err := parseTask(parser, next.Spec)
			if err != nil {
				s.logger.Error("invalid stored schedule", zap.String("task", name), zap.Error(err))
				continue
			}
			s.attachTaskLocked(name, schedule)
		}
	}
	return nil
}
