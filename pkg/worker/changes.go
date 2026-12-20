package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// TaskSettings 是可以通过管理接口修改的配置快照。
type TaskSettings struct {
	Spec        string `json:"spec"`
	Enabled     bool   `json:"enabled"`
	Concurrent  bool   `json:"concurrent"`
	Distributed bool   `json:"distributed"`
	Timeout     string `json:"timeout"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
	Group       string `json:"group"`
}

// TaskChange 记录一次成功的配置操作，ChangedAt 为 Unix 毫秒。
type TaskChange struct {
	ID         uint64       `json:"id" gorm:"primaryKey;autoIncrement"`
	Task       string       `json:"task"`
	Action     string       `json:"action"`
	Source     string       `json:"source"`
	Actor      string       `json:"actor,omitempty"`
	Peer       string       `json:"peer,omitempty"`
	InstanceID string       `json:"instance_id"`
	SessionID  string       `json:"session_id"`
	ChangedAt  int64        `json:"changed_at"`
	Before     TaskSettings `json:"before" gorm:"column:before_json;serializer:json"`
	After      TaskSettings `json:"after" gorm:"column:after_json;serializer:json"`
}

type actorKey struct{}
type peerKey struct{}

// WithTaskActor 供调用方或认证中间件传入已核实的操作者标识。
func WithTaskActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, strings.TrimSpace(actor))
}

func governorChange(ctx context.Context, r *http.Request) context.Context {
	return context.WithValue(ctx, peerKey{}, r.RemoteAddr)
}

func (s *Scheduler) newTaskChange(ctx context.Context, name string, u *TaskUpdate) TaskChange {
	c := TaskChange{Task: name, InstanceID: s.InstanceID(), SessionID: s.sessionID, Source: "go", Action: "update"}
	c.Actor, _ = ctx.Value(actorKey{}).(string)
	if peer, ok := ctx.Value(peerKey{}).(string); ok {
		c.Source = "governor"
		c.Peer = peer
	}
	if u == nil {
		c.Action = "reset"
	} else if u.Enabled != nil && u.Spec == nil && u.Concurrent == nil && u.Distributed == nil && u.Timeout == nil && u.Group == nil && u.DisplayName == nil && u.Description == nil {
		c.Action = "disable"
		if *u.Enabled {
			c.Action = "enable"
		}
	}
	return c
}

func snapshotSettings(v TaskConfig) TaskSettings {
	return TaskSettings{Spec: v.Spec, Enabled: v.enabled(), Concurrent: v.Concurrent, Distributed: v.Distributed,
		Timeout: v.Timeout.String(), DisplayName: v.DisplayName, Description: v.Description, Group: v.Group}
}

func (c *TaskChange) setSnapshots(before, after TaskConfig) {
	c.ChangedAt = time.Now().UnixMilli()
	c.Before, c.After = snapshotSettings(before), snapshotSettings(after)
}

func (t *taskStore) changeDDL() string {
	id := "INTEGER PRIMARY KEY AUTOINCREMENT"
	if t.db.Dialector.Name() == "postgres" {
		id = "BIGSERIAL PRIMARY KEY"
	} else if t.db.Dialector.Name() == "mysql" {
		id = "BIGINT AUTO_INCREMENT PRIMARY KEY"
	}
	return fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
 id %s, task VARCHAR(128) NOT NULL, action VARCHAR(16) NOT NULL, source VARCHAR(16) NOT NULL,
 actor TEXT NOT NULL, peer TEXT NOT NULL, instance_id VARCHAR(128) NOT NULL,
 session_id VARCHAR(64) NOT NULL, changed_at BIGINT NOT NULL, before_json TEXT NOT NULL, after_json TEXT NOT NULL
 )`, t.quote(t.changeTable), id)
}

// 在同一事务中锁定最新配置、修改并写审计，失败时不更新本机调度。
func (t *taskStore) changeSettings(ctx context.Context, defaults TaskConfig, c *TaskChange, update *TaskUpdate, apply func(TaskConfig) (TaskConfig, error)) error {
	var invalid error
	err := t.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		store := *t
		store.db = tx
		var state TaskState
		// 启动前可能尚未初始化状态行。
		seed := []TaskState{newTaskState(c.Task, defaults)}
		if err := tx.Table(t.stateTable).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "task"}}, DoNothing: true}).Create(&seed).Error; err != nil {
			return err
		}
		if err := tx.Table(t.stateTable).Clauses(clause.Locking{Strength: "UPDATE"}).Where("task = ?", c.Task).Take(&state).Error; err != nil {
			return err
		}
		before := state.apply(defaults)
		after, err := apply(before)
		if err != nil {
			invalid = err
			return err
		}
		if err := store.saveTask(ctx, c.Task, after, update); err != nil {
			return err
		}
		saved, err := store.loadTask(ctx, c.Task)
		if err != nil {
			return err
		}
		c.setSnapshots(before, after)
		if snapshotSettings(saved.apply(defaults)) != c.After {
			return errors.New("settings not persisted")
		}
		res := tx.Table(t.changeTable).Create(c)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errors.New("change audit not persisted")
		}
		return nil
	})
	if invalid != nil {
		return invalid
	}
	if err != nil {
		return fmt.Errorf("%w: save settings: %w", errTaskStore, err)
	}
	return nil
}

func (s *Scheduler) rememberChange(c TaskChange) {
	s.changeSeq++
	c.ID = s.changeSeq
	if len(s.changes) == 200 {
		s.changes = s.changes[1:]
	}
	s.changes = append(s.changes, c)
}

// TaskChanges 按 ID 倒序查询，beforeID 为 0 时从最新记录开始。
func (s *Scheduler) TaskChanges(ctx context.Context, task string, beforeID uint64, limit int) ([]TaskChange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 100 {
		return nil, errors.New("limit must be 1..100")
	}
	list := []TaskChange{}
	if t := s.getStore(); t != nil {
		q := t.db.WithContext(ctx).Table(t.changeTable)
		if task != "" {
			q = q.Where("task = ?", task)
		}
		if beforeID > 0 {
			q = q.Where("id < ?", beforeID)
		}
		err := q.Order("id DESC").Limit(limit).Find(&list).Error
		return list, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.changes) - 1; i >= 0 && len(list) < limit; i-- {
		c := s.changes[i]
		if (task == "" || task == c.Task) && (beforeID == 0 || c.ID < beforeID) {
			list = append(list, c)
		}
	}
	return list, nil
}

func taskChanges(s *Scheduler, ctx context.Context, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var before uint64
	var limit int
	var err error
	if q.Has("before_id") {
		before, err = strconv.ParseUint(q.Get("before_id"), 10, 63)
		if err != nil {
			writeError(w, 400, "invalid before_id")
			return
		}
	}
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > 100 {
			writeError(w, 400, "limit must be 1..100")
			return
		}
	}
	list, err := s.TaskChanges(ctx, strings.TrimSpace(q.Get("task")), before, limit)
	if err != nil {
		writeError(w, 500, "task change query failed")
		return
	}
	writeOK(w, list)
}
