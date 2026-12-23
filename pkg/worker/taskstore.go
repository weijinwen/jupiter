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
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/singleton"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 任务执行状态
const (
	// TaskStatusSuccess 执行成功
	TaskStatusSuccess     = "success"
	TaskStatusRunning     = "running"
	TaskStatusInterrupted = "interrupted"
	// TaskStatusFailed 执行失败
	TaskStatusFailed = "failed"
	// TaskStatusPanic 执行 panic
	TaskStatusPanic = "panic"
	// TaskStatusTimeout 执行超时
	TaskStatusTimeout = "timeout"
	// TaskStatusCancelled 执行上下文被取消
	TaskStatusCancelled = "cancelled"
	// TaskStatusSkipped 上次未结束，本次触发被跳过
	TaskStatusSkipped = "skipped"
)

// 任务触发来源
const (
	// TaskTriggerCron 由 cron 表达式到点触发
	TaskTriggerCron = "cron"
	// TaskTriggerImmediately 调度器启动时立即触发
	TaskTriggerImmediately = "immediately"
	// TaskTriggerManual 通过管理接口手动触发
	TaskTriggerManual = "manual"
)

// TaskLog 一次任务执行的日志记录
type TaskLog struct {
	Progress        int    `json:"progress" gorm:"column:progress"`
	StopRequested   bool   `json:"stop_requested" gorm:"column:stop_requested"`
	RetryOf         string `json:"retry_of,omitempty" gorm:"column:retry_of"`
	RetryOfID       uint64 `json:"retry_of_id,omitempty" gorm:"column:retry_of_id"`
	SessionID       string `json:"session_id,omitempty" gorm:"column:session_id"`
	HeartbeatAt     int64  `json:"heartbeat_at" gorm:"column:heartbeat_at"`
	RetryCount      int    `json:"retry_count" gorm:"column:retry_count"`
	RunID           string `json:"run_id" gorm:"column:run_id"`
	InstanceID      string `json:"instance_id" gorm:"column:instance_id"`
	HostName        string `json:"hostname" gorm:"column:hostname"`
	OutputTruncated bool   `json:"output_truncated" gorm:"column:output_truncated"`
	ID              uint64 `json:"id" gorm:"column:id;primaryKey;autoIncrement"`
	Task            string `json:"task" gorm:"column:task"`
	Status          string `json:"status" gorm:"column:status"`
	Trigger         string `json:"trigger" gorm:"column:trigger_type"`
	StartAt         int64  `json:"start_at" gorm:"column:start_at"`
	EndAt           int64  `json:"end_at" gorm:"column:end_at"`
	DurationMs      int64  `json:"duration_ms" gorm:"column:duration_ms"`
	Error           string `json:"error" gorm:"column:error"`
	Output          string `json:"output" gorm:"column:output"`
	CreateAt        int64  `json:"create_at" gorm:"column:create_at"`
}

// TaskState 常驻任务的持久化调度设置。
type TaskState struct {
	TimeoutNS   *int64  `gorm:"column:timeout_ns"`
	DisplayName *string `gorm:"column:display_name"`
	Description *string `gorm:"column:description"`
	Group       *string `gorm:"column:task_group"`
	ID          uint64  `gorm:"column:id;primaryKey;autoIncrement"`
	Task        string  `gorm:"column:task"`
	Enabled     int8    `gorm:"column:enabled"`
	Spec        *string `gorm:"column:spec"`
	Concurrent  *bool   `gorm:"column:concurrent"`
	Distributed *bool   `gorm:"column:distributed"`
	UpdateAt    int64   `gorm:"column:update_at"`
}

func newTaskState(name string, config TaskConfig) TaskState {
	state := TaskState{
		Task:        name,
		Spec:        &config.Spec,
		Concurrent:  &config.Concurrent,
		Distributed: &config.Distributed,
		UpdateAt:    time.Now().Unix(),
	}
	if config.enabled() {
		state.Enabled = 1
	}
	return state
}

func (state TaskState) apply(config TaskConfig) TaskConfig {
	// 无效的手工写入不能把原有的超时保护变成无限等待。
	if state.TimeoutNS != nil && *state.TimeoutNS >= 0 {
		config.Timeout = time.Duration(*state.TimeoutNS)
	}
	enabled := state.Enabled == 1
	config.Enable = &enabled
	if state.Spec != nil {
		config.Spec = *state.Spec
	}
	if state.Concurrent != nil {
		config.Concurrent = *state.Concurrent
	}
	if state.Distributed != nil {
		config.Distributed = *state.Distributed
	}
	if state.DisplayName != nil {
		config.DisplayName = *state.DisplayName
	}
	if state.Description != nil {
		config.Description = *state.Description
	}
	if state.Group != nil {
		config.Group = *state.Group
	}
	return config
}

// LogQuery 任务执行日志查询条件
type LogQuery struct {
	Summary bool // 列表省略输出正文
	// InstanceID 按执行实例标识过滤
	InstanceID string
	// Task 按任务名过滤
	Task string
	// Status 按执行状态过滤
	Status string
	// StartAt 开始时间下限（Unix 秒，含）
	StartAt int64
	// EndAt 结束时间上限（Unix 秒，含）
	EndAt int64
	// Page 页码，从 1 开始
	Page int
	// PageSize 每页条数，默认 20，最大 200
	PageSize int
}

// normalize 标准化分页参数
func (q LogQuery) normalize() LogQuery {
	if q.Page < 1 {
		q.Page = 1
	}
	if q.PageSize <= 0 {
		q.PageSize = 20
	} else if q.PageSize > 200 {
		q.PageSize = 200
	}
	return q
}

// taskStore 任务日志与调度设置的 gorm 存储。
// 通过 singleton 复用已初始化的数据源，避免 worker 反向依赖 pkg/store/gorm。
type taskStore struct {
	db            *gorm.DB
	logTable      string
	stateTable    string
	leaseTable    string
	instanceTable string
	changeTable   string
}

// newTaskStore 按数据源名创建存储，并自动建表。
// name 为 [jupiter.database.<name>] 的配置名。
func newTaskStore(name, tablePrefix string) (*taskStore, error) {
	return openTaskStore(name, tablePrefix, "auto", "")
}

func openTaskStore(name, tablePrefix, mode, schema string) (*taskStore, error) {
	key := constant.ConfigKey("database." + name)
	val, ok := singleton.Load(constant.ModuleStoreGorm, key)
	if !ok || val == nil {
		return nil, fmt.Errorf("gorm datasource %q is not initialized", key)
	}
	db, ok := val.(*gorm.DB)
	if !ok || db == nil {
		return nil, fmt.Errorf("gorm datasource %q has unexpected type", key)
	}

	prefix := sanitizeIdentifier(tablePrefix)
	if prefix == "" {
		prefix = "m_"
	}
	if schema != "" {
		if db.Dialector.Name() != "postgres" {
			return nil, fmt.Errorf("worker schema requires a PostgreSQL datasource")
		}
		if len(schema) > 63 || sanitizeIdentifier(schema) != schema {
			return nil, fmt.Errorf("invalid worker schema: %q", schema)
		}
		prefix = schema + "." + prefix
	}
	store := &taskStore{
		db:            db,
		logTable:      prefix + "worker_task_logs",
		stateTable:    prefix + "worker_task_states",
		leaseTable:    prefix + "worker_task_leases",
		instanceTable: prefix + "worker_instances",
		changeTable:   prefix + "worker_task_changes",
	}
	var err error
	switch mode {
	case "", "auto":
		err = store.migrate()
	case "validate":
		err = store.validateSchema()
	case "manual":
	default:
		return nil, fmt.Errorf("invalid schemaMode: %q", mode)
	}
	if err != nil {
		return nil, err
	}
	return store, nil
}

// sanitizeIdentifier 只保留字母、数字与下划线，避免表名注入
func sanitizeIdentifier(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// quote 按数据库方言给标识符加引号
func (t *taskStore) quote(name string) string {
	if t.db.Dialector.Name() == "mysql" {
		return "`" + name + "`"
	}
	return `"` + strings.ReplaceAll(name, ".", `"."`) + `"`
}

// migrate 自动创建日志表与状态表（CREATE TABLE IF NOT EXISTS），支持 MySQL/PostgreSQL/SQLite
func (t *taskStore) migrate() error {
	dialect := t.db.Dialector.Name()
	logTable := t.quote(t.logTable)
	stateTable := t.quote(t.stateTable)

	var stmts []string
	switch dialect {
	case "mysql":
		stmts = []string{
			fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  `+"`id`"+` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '主键ID',
  `+"`instance_id`"+` varchar(128) NOT NULL DEFAULT '' COMMENT '执行实例标识',
  `+"`hostname`"+` varchar(128) NOT NULL DEFAULT '' COMMENT '执行机器名',
  `+"`task`"+` varchar(128) NOT NULL DEFAULT '' COMMENT '任务名',
  `+"`status`"+` varchar(16) NOT NULL DEFAULT '' COMMENT '执行状态',
  `+"`trigger_type`"+` varchar(16) NOT NULL DEFAULT '' COMMENT '触发来源: cron/immediately/manual',
  `+"`start_at`"+` bigint NOT NULL DEFAULT 0 COMMENT '开始时间',
  `+"`end_at`"+` bigint NOT NULL DEFAULT 0 COMMENT '结束时间',
  `+"`duration_ms`"+` bigint NOT NULL DEFAULT 0 COMMENT '耗时(毫秒)',
  `+"`error`"+` text COMMENT '错误信息',
  `+"`output`"+` longtext COMMENT '执行输出',
  `+"`create_at`"+` bigint NOT NULL DEFAULT 0 COMMENT '创建时间',
  PRIMARY KEY (`+"`id`"+`),
  KEY `+"`idx_task_create`"+` (`+"`task`"+`,`+"`create_at`"+`),
  KEY `+"`idx_create_at`"+` (`+"`create_at`"+`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='定时任务执行日志'`, logTable),
			fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  `+"`id`"+` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '主键ID',
  `+"`task`"+` varchar(128) NOT NULL DEFAULT '' COMMENT '任务名',
  `+"`enabled`"+` tinyint NOT NULL DEFAULT 0 COMMENT '是否启用: 0=关闭,1=开启',
  `+"`spec`"+` text COMMENT 'Cron 表达式或 @every 间隔',
  `+"`concurrent`"+` boolean COMMENT '是否允许同一任务并行执行',
  `+"`distributed`"+` boolean COMMENT '是否启用分布式租约去重',
  `+"`display_name`"+` varchar(128) COMMENT '任务展示名',
  `+"`description`"+` text COMMENT '任务描述',
  `+"`task_group`"+` varchar(128) COMMENT '任务分组',
  `+"`update_at`"+` bigint NOT NULL DEFAULT 0 COMMENT '更新时间',
  PRIMARY KEY (`+"`id`"+`),
  UNIQUE KEY `+"`uk_task`"+` (`+"`task`"+`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='定时任务调度设置'`, stateTable),
		}
	case "postgres":
		stmts = []string{
			fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  "id" BIGSERIAL PRIMARY KEY,
  "task" VARCHAR(128) NOT NULL DEFAULT '',
  "instance_id" VARCHAR(128) NOT NULL DEFAULT '',
  "hostname" VARCHAR(128) NOT NULL DEFAULT '',
  "status" VARCHAR(16) NOT NULL DEFAULT '',
  "trigger_type" VARCHAR(16) NOT NULL DEFAULT '',
  "start_at" BIGINT NOT NULL DEFAULT 0,
  "end_at" BIGINT NOT NULL DEFAULT 0,
  "duration_ms" BIGINT NOT NULL DEFAULT 0,
  "error" TEXT,
  "output" TEXT,
  "create_at" BIGINT NOT NULL DEFAULT 0
)`, logTable),
			fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s ("task", "create_at")`,
				t.quote(workerIndexName(t.logTable, "_task_create_idx")), logTable),
			fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s ("create_at")`,
				t.quote(workerIndexName(t.logTable, "_create_at_idx")), logTable),
			fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  "id" BIGSERIAL PRIMARY KEY,
  "task" VARCHAR(128) NOT NULL DEFAULT '',
  "enabled" SMALLINT NOT NULL DEFAULT 0,
  "spec" TEXT,
  "concurrent" BOOLEAN,
  "distributed" BOOLEAN,
  "display_name" VARCHAR(128),
  "description" TEXT,
  "task_group" VARCHAR(128),
  "update_at" BIGINT NOT NULL DEFAULT 0,
  UNIQUE ("task")
)`, stateTable),
		}
	case "sqlite":
		stmts = []string{
			fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "task" VARCHAR(128) NOT NULL DEFAULT '',
  "instance_id" VARCHAR(128) NOT NULL DEFAULT '',
  "hostname" VARCHAR(128) NOT NULL DEFAULT '',
  "status" VARCHAR(16) NOT NULL DEFAULT '',
  "trigger_type" VARCHAR(16) NOT NULL DEFAULT '',
  "start_at" BIGINT NOT NULL DEFAULT 0,
  "end_at" BIGINT NOT NULL DEFAULT 0,
  "duration_ms" BIGINT NOT NULL DEFAULT 0,
  "error" TEXT,
  "output" TEXT,
  "create_at" BIGINT NOT NULL DEFAULT 0
)`, logTable),
			fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s ("task", "create_at")`,
				t.quote(t.logTable+"_task_create_idx"), logTable),
			fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s ("create_at")`,
				t.quote(t.logTable+"_create_at_idx"), logTable),
			fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "task" VARCHAR(128) NOT NULL DEFAULT '',
  "enabled" INTEGER NOT NULL DEFAULT 0,
  "spec" TEXT,
  "concurrent" BOOLEAN,
  "distributed" BOOLEAN,
  "display_name" VARCHAR(128),
  "description" TEXT,
  "task_group" VARCHAR(128),
  "update_at" BIGINT NOT NULL DEFAULT 0,
  UNIQUE ("task")
)`, stateTable),
		}
	default:
		return fmt.Errorf("unsupported database dialect for worker task store: %s", dialect)
	}

	stmts = append(stmts, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
        task VARCHAR(128) PRIMARY KEY, owner_id VARCHAR(64) NOT NULL,
        expires_at BIGINT NOT NULL, last_slot BIGINT NOT NULL, last_start BIGINT NOT NULL
    )`, t.quote(t.leaseTable)))
	stmts = append(stmts, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		session_id VARCHAR(64) PRIMARY KEY, instance_id VARCHAR(128) NOT NULL,
		hostname VARCHAR(128) NOT NULL, started_at BIGINT NOT NULL,
		heartbeat_at BIGINT NOT NULL, stopped_at BIGINT NOT NULL DEFAULT 0
	)`, t.quote(t.instanceTable)))
	stmts = append(stmts, t.changeDDL())
	for _, stmt := range stmts {
		if err := t.db.Exec(stmt).Error; err != nil {
			return fmt.Errorf("create worker task table failed: %w", err)
		}
	}
	outputType := "TEXT"
	if dialect == "mysql" {
		outputType = "LONGTEXT COMMENT '执行输出'"
	}
	for _, column := range []struct{ table, name, definition string }{
		{t.logTable, "output", outputType},
		{t.logTable, "run_id", "VARCHAR(64)"},
		{t.logTable, "instance_id", "VARCHAR(128) NOT NULL DEFAULT ''"},
		{t.logTable, "hostname", "VARCHAR(128) NOT NULL DEFAULT ''"},
		{t.logTable, "output_truncated", "BOOLEAN"},
		{t.logTable, "heartbeat_at", "BIGINT NOT NULL DEFAULT 0"},
		{t.logTable, "retry_count", "INTEGER NOT NULL DEFAULT 0"},
		{t.logTable, "progress", "INTEGER NOT NULL DEFAULT 0"},
		{t.logTable, "stop_requested", "BOOLEAN NOT NULL DEFAULT FALSE"},
		{t.logTable, "session_id", "VARCHAR(64)"},
		{t.logTable, "retry_of", "VARCHAR(64)"},
		{t.logTable, "retry_of_id", "BIGINT"},
		{t.stateTable, "timeout_ns", "BIGINT"},
		{t.stateTable, "spec", "TEXT"},
		{t.stateTable, "concurrent", "BOOLEAN"},
		{t.stateTable, "distributed", "BOOLEAN"},
		{t.stateTable, "display_name", "VARCHAR(128)"},
		{t.stateTable, "description", "TEXT"},
		{t.stateTable, "task_group", "VARCHAR(128)"},
	} {
		if err := t.ensureColumn(column.table, column.name, column.definition); err != nil {
			return err
		}
	}
	// 旧表补齐心跳字段后再建索引，避免每次巡检扫描所有历史日志。
	migrator := t.db.Migrator()
	for _, idx := range []struct{ table, suffix, mysql, columns string }{
		{t.logTable, "_heartbeat_idx", "idx_status_heartbeat", "status, heartbeat_at"},
		{t.logTable, "_run_id_idx", "idx_run_id", "run_id"},
		{t.logTable, "_stop_idx", "idx_session_stop", "session_id, status, stop_requested"},
		{t.changeTable, "_task_idx", "idx_task_change", "task, id"},
	} {
		index := workerIndexName(idx.table, idx.suffix)
		if dialect == "mysql" {
			index = idx.mysql
		}
		if !migrator.HasIndex(idx.table, index) {
			stmt := fmt.Sprintf("CREATE INDEX %s ON %s (%s)", t.quote(index), t.quote(idx.table), idx.columns)
			if err := t.db.Exec(stmt).Error; err != nil && !migrator.HasIndex(idx.table, index) {
				return fmt.Errorf("create worker index %s: %w", index, err)
			}
		}
	}
	return nil
}

// PostgreSQL 将索引建在表所在的 schema，CREATE INDEX 的索引名只使用本地名称。
func workerIndexName(table, suffix string) string {
	if _, base, qualified := strings.Cut(table, "."); qualified {
		table = base
	}
	return table + suffix
}

func (t *taskStore) ensureColumn(table, name, definition string) error {
	migrator := t.db.Migrator()
	if migrator.HasColumn(table, name) {
		return nil
	}
	alter := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", t.quote(table), t.quote(name), definition)
	if err := t.db.Exec(alter).Error; err != nil && !migrator.HasColumn(table, name) {
		return fmt.Errorf("add %s.%s column failed: %w", table, name, err)
	}
	return nil
}

// AppendLog 写入一条任务执行日志
func (t *taskStore) AppendLog(ctx context.Context, log *TaskLog) error {
	if log.CreateAt == 0 {
		log.CreateAt = time.Now().Unix()
	}
	return t.db.WithContext(ctx).Table(t.logTable).Create(log).Error
}

// QueryLogs 分页查询任务执行日志（按 ID 倒序）
func (t *taskStore) QueryLogs(ctx context.Context, q LogQuery) ([]TaskLog, int64, error) {
	q = q.normalize()
	query := t.db.WithContext(ctx).Table(t.logTable)
	if q.InstanceID != "" {
		query = query.Where("instance_id = ?", q.InstanceID)
	}
	if q.Task != "" {
		query = query.Where("task = ?", q.Task)
	}
	if q.Status != "" {
		query = query.Where("status = ?", q.Status)
	}
	if q.StartAt > 0 {
		query = query.Where("create_at >= ?", q.StartAt)
	}
	if q.EndAt > 0 {
		query = query.Where("create_at <= ?", q.EndAt)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return []TaskLog{}, 0, nil
	}

	if q.Summary {
		query = query.Model(&TaskLog{}).Omit("output")
	}
	logs := make([]TaskLog, 0, q.PageSize)
	err := query.Order("id DESC").
		Offset((q.Page - 1) * q.PageSize).
		Limit(q.PageSize).
		Find(&logs).Error
	if err != nil {
		return nil, 0, err
	}
	return logs, total, nil
}

// syncTasks 补齐常驻任务设置，并清理已从命令注册表移除的任务状态。
func (t *taskStore) syncTasks(ctx context.Context, tasks map[string]TaskConfig, commands map[string]struct{}) error {
	shared := false
	seeds := make([]TaskState, 0, len(tasks))
	for name, config := range tasks {
		shared = shared || config.Distributed
		seeds = append(seeds, newTaskState(name, config))
	}
	sort.Slice(seeds, func(i, j int) bool { return seeds[i].Task < seeds[j].Task })
	return t.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if len(seeds) != 0 {
			conflict := clause.OnConflict{Columns: []clause.Column{{Name: "task"}}, DoNothing: true}
			if err := tx.Table(t.stateTable).Clauses(conflict).CreateInBatches(&seeds, 100).Error; err != nil {
				return err
			}
		}
		var states []TaskState
		if err := tx.Table(t.stateTable).Order("task").Find(&states).Error; err != nil {
			return err
		}
		var removedIDs []uint64
		for _, state := range states {
			if state.Distributed != nil && *state.Distributed {
				shared = true
			}
			config, scheduled := tasks[state.Task]
			if !scheduled {
				// 滚动发布期间其他实例可能仍使用本机未注册的任务。
				if _, registered := commands[state.Task]; !registered {
					removedIDs = append(removedIDs, state.ID)
				}
				continue
			}
			if state.Spec == nil {
				if err := t.fillTaskField(tx, state.Task, "spec", config.Spec); err != nil {
					return err
				}
			}
			if state.Concurrent == nil {
				if err := t.fillTaskField(tx, state.Task, "concurrent", config.Concurrent); err != nil {
					return err
				}
			}
			if state.Distributed == nil {
				if err := t.fillTaskField(tx, state.Task, "distributed", config.Distributed); err != nil {
					return err
				}
			}
			applied := state.apply(config)
			shared = shared || applied.Distributed
			tasks[state.Task] = applied
		}
		if shared {
			removedIDs = nil
		}
		for ids := range slices.Chunk(removedIDs, 100) {
			if err := tx.Table(t.stateTable).Where("id IN ?", ids).Delete(&TaskState{}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (t *taskStore) fillTaskField(tx *gorm.DB, task, column string, value any) error {
	return tx.Table(t.stateTable).Where("task = ?", task).
		Where(t.quote(column)+" IS NULL").UpdateColumn(column, value).Error
}

func (t *taskStore) loadTask(ctx context.Context, name string) (TaskState, error) {
	var state TaskState
	err := t.db.WithContext(ctx).Table(t.stateTable).Where("task = ?", name).Take(&state).Error
	return state, err
}

// saveTask 仅覆盖本次指定的字段，避免多实例修改不同字段时相互覆盖。
func (t *taskStore) saveTask(ctx context.Context, name string, config TaskConfig, update *TaskUpdate) error {
	columns := []string{"update_at"}
	if update == nil || update.Spec != nil {
		columns = append(columns, "spec")
	}
	if update == nil || update.Enabled != nil {
		columns = append(columns, "enabled")
	}
	if update == nil || update.Concurrent != nil {
		columns = append(columns, "concurrent")
	}
	if update == nil || update.Distributed != nil {
		columns = append(columns, "distributed")
	}
	state := newTaskState(name, config)
	if update == nil || update.Timeout != nil {
		columns = append(columns, "timeout_ns")
		if update != nil {
			ns := int64(config.Timeout)
			state.TimeoutNS = &ns
		}
	}
	if update == nil || update.DisplayName != nil {
		columns = append(columns, "display_name")
		if update != nil {
			v := config.DisplayName
			state.DisplayName = &v
		}
	}
	if update == nil || update.Description != nil {
		columns = append(columns, "description")
		if update != nil {
			v := config.Description
			state.Description = &v
		}
	}
	if update == nil || update.Group != nil {
		columns = append(columns, "task_group")
		if update != nil {
			v := config.Group
			state.Group = &v
		}
	}
	return t.db.WithContext(ctx).Table(t.stateTable).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "task"}},
		DoUpdates: clause.AssignmentColumns(columns),
	}).Create(&state).Error
}

// CleanupLogs 删除 create_at 早于 before 的执行日志
func (t *taskStore) CleanupLogs(ctx context.Context, before int64) (int64, error) {
	var total int64
	for {
		var ids []uint64
		db := t.db.WithContext(ctx).Table(t.logTable)
		if err := db.Where("create_at < ? AND status <> ?", before, TaskStatusRunning).Order("id").Limit(500).Pluck("id", &ids).Error; err != nil {
			return total, err
		}
		if len(ids) == 0 {
			return total, nil
		}
		res := t.db.WithContext(ctx).Table(t.logTable).Where("id IN ? AND create_at < ? AND status <> ?", ids, before, TaskStatusRunning).Delete(&TaskLog{})
		total += res.RowsAffected
		if res.Error != nil || len(ids) < 500 {
			return total, res.Error
		}
	}
}
