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
	"crypto/rand"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/hooks"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// defaultStopTimeout 调度器停止时等待在跑任务的默认上限
const defaultStopTimeout = 10 * time.Second

// 任务类型与配置来源（管理接口返回）
const (
	TaskTypeResident = "resident"
	TaskTypeOneShot  = "oneshot"

	TaskSourceCode     = "code"
	TaskSourceTOML     = "toml"
	TaskSourceCodeTOML = "code+toml"
)

// resolveSchedulerCommand 解析当前命令行模式，测试可替换
var resolveSchedulerCommand = resolveCommand
var errTaskStore = errors.New("worker task store error")

// SchedulerConfig 常驻调度器配置，对应 [jupiter.cron.worker]
type SchedulerConfig struct {
	// Enable 是否启用常驻调度，默认 false
	Enable bool `json:"enable" toml:"enable"`
	// WithSeconds 为 true 时 cron 表达式按 6 段（含秒）解析，默认 5 段；@every 不受影响
	WithSeconds bool `json:"withSeconds" toml:"withSeconds"`
	// ImmediatelyRun 为 true 时调度器启动后异步立即触发每个启用任务一次
	ImmediatelyRun bool `json:"immediatelyRun" toml:"immediatelyRun"`
	// StopTimeout 停止时等待在跑任务的上限，默认 10s
	StopTimeout time.Duration `json:"stopTimeout" toml:"stopTimeout"`
	// Store 任务日志与调度设置使用的 gorm 数据源名（[jupiter.database.<name>]）。
	// 为空时调度设置仅保留在内存中。
	Store string `json:"store" toml:"store"`
	// StoreFailurePolicy 支持 stop（默认）、retry、memory。
	StoreFailurePolicy string `json:"storeFailurePolicy" toml:"storeFailurePolicy"`
	// SyncInterval 轮询共享任务设置的间隔，默认 5 秒。
	SyncInterval time.Duration `json:"syncInterval" toml:"syncInterval"`
	// LogRetentionDays 默认 0 不自动清理。
	LogRetentionDays int `json:"logRetentionDays" toml:"logRetentionDays"`
	// MaxOutputSize 每次执行最多保留的输出字节数，默认 1 MiB。
	MaxOutputSize int `json:"maxOutputSize" toml:"maxOutputSize"`
	// TablePrefix 日志表与状态表的表名前缀，默认 m_
	TablePrefix string `json:"tablePrefix" toml:"tablePrefix"`
	// Tasks 任务名（即 worker 命令名）到调度配置的映射
	Tasks map[string]TaskConfig `json:"tasks" toml:"tasks"`
}

// TaskConfig 单个常驻任务的调度配置
type TaskConfig struct {
	// Distributed 使用存储租约，优先于 Concurrent。
	Distributed bool `json:"distributed" toml:"distributed"`
	// Spec cron 表达式或 @every 间隔，如 "*/5 * * * *"、"@every 10s"
	Spec string `json:"spec" toml:"spec"`
	// Enable 任务开关，未配置视为 true
	Enable *bool `json:"enable" toml:"enable"`
	// Concurrent 为 true 时允许同一任务并发执行，默认 false（上次未结束则跳过本次触发）
	Concurrent bool `json:"concurrent" toml:"concurrent"`
	// Timeout 单次执行超时，0 表示不限制
	Timeout time.Duration `json:"timeout" toml:"timeout"`
}

// enabled 返回任务是否启用，未显式配置时默认启用
func (c TaskConfig) enabled() bool {
	return c.Enable == nil || *c.Enable
}

// TaskUpdate 修改常驻任务的调度设置。nil 字段沿用当前值。
type TaskUpdate struct {
	Spec       *string `json:"spec"`
	Enabled    *bool   `json:"enabled"`
	Concurrent *bool   `json:"concurrent"`
}

// TaskInfo 调度任务信息，供管理接口展示
type TaskInfo struct {
	State       string     `json:"state"`
	NextRunAt   *time.Time `json:"next_run_at,omitempty"`
	Runs        []RunInfo  `json:"runs,omitempty"`
	Manual      bool       `json:"manual"`
	Distributed bool       `json:"distributed"`
	Name        string     `json:"name"`
	Type        string     `json:"type"` // resident=可常驻调度, oneshot=一次性命令
	Enabled     bool       `json:"enabled"`
	Spec        string     `json:"spec"`
	Concurrent  bool       `json:"concurrent"`
	Timeout     string     `json:"timeout"`
	Source      string     `json:"source"` // code / toml / code+toml
	LastRun     *TaskLog   `json:"last_run,omitempty"`
}

// DefaultSchedulerConfig 返回调度器默认配置
func DefaultSchedulerConfig() *SchedulerConfig {
	return &SchedulerConfig{
		StopTimeout:        defaultStopTimeout,
		SyncInterval:       5 * time.Second,
		MaxOutputSize:      1 << 20,
		StoreFailurePolicy: "stop",
	}
}

// SchedulerConfigFromConf 从 [jupiter.cron.worker] 读取调度器配置
func SchedulerConfigFromConf() *SchedulerConfig {
	config := DefaultSchedulerConfig()
	key := constant.ConfigKey("cron", "worker")
	if err := conf.UnmarshalKey(key, config, conf.TagName("toml")); err != nil &&
		!errors.Is(err, conf.ErrInvalidKey) {
		xlog.Jupiter().Error("parse cron worker config failed",
			xlog.FieldKey(key), xlog.FieldErr(err))
	}
	if config.StopTimeout <= 0 {
		config.StopTimeout = defaultStopTimeout
	}
	return config
}

// Scheduler 基于 cron 表达式的常驻任务调度器。
// 任务名即 worker 命令名，执行时走已注册的命令。
type Scheduler struct {
	config *SchedulerConfig
	logger *zap.Logger

	// controlMu 串行化启动同步和管理修改，包括写库。
	controlMu sync.Mutex
	mu        sync.Mutex
	cron      *cron.Cron
	entries   map[string]*scheduledTask
	settings  map[string]TaskConfig
	running   map[string]int
	active    map[string]*activeRun
	// store 日志与调度设置存储。
	store            *taskStore
	storeTried       bool
	storeUnavailable bool
	baseCtx          context.Context
	cancel           context.CancelFunc
	wg               sync.WaitGroup
	starting         bool
	started          bool
	stopped          bool
	stopDone         chan struct{}
	// lastResults 各任务最近一次执行结果
	lastResults map[string]*TaskLog
}

type scheduledTask struct {
	id cron.EntryID
}

// NewScheduler 创建调度器，不启动
func NewScheduler(config *SchedulerConfig) *Scheduler {
	if config == nil {
		config = DefaultSchedulerConfig()
	}
	cloned := *config
	config = &cloned
	if config.SyncInterval <= 0 {
		config.SyncInterval = 5 * time.Second
	}
	if config.MaxOutputSize <= 0 {
		config.MaxOutputSize = 1 << 20
	}
	if config.StopTimeout <= 0 {
		config.StopTimeout = defaultStopTimeout
	}
	return &Scheduler{
		config:      config,
		logger:      xlog.Jupiter(),
		entries:     make(map[string]*scheduledTask),
		settings:    make(map[string]TaskConfig),
		running:     make(map[string]int),
		active:      make(map[string]*activeRun),
		lastResults: make(map[string]*TaskLog),
	}
}

// newParser 按 withSeconds 构造 cron 解析器
func (s *Scheduler) newParser() cron.Parser {
	if s.config.WithSeconds {
		return cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
	}
	return cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
}

// initStore 在持有 controlMu 时初始化存储。
func (s *Scheduler) initStore() *taskStore {
	if s.storeTried {
		return s.getStore()
	}
	s.storeTried = true
	if s.config.Store == "" {
		return nil
	}
	store, err := newTaskStore(s.config.Store, s.config.TablePrefix)
	if err != nil {
		s.logger.Error("init worker task store failed",
			zap.String("store", s.config.Store), xlog.FieldErr(err))
		return nil
	}
	s.mu.Lock()
	s.store = store
	s.mu.Unlock()
	return store
}

// getStore 返回当前存储（可能为 nil）
func (s *Scheduler) getStore() *taskStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store
}

func (s *Scheduler) isRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started && !s.stopped
}

// Start 注册并启动所有启用的任务。
// 未启用的任务、未注册的命令、空或非法的表达式只记日志并跳过，不影响其余任务。
func (s *Scheduler) Start() error {
	s.controlMu.Lock()
	defer s.controlMu.Unlock()

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errors.New("scheduler already stopped")
	}
	if s.started {
		s.mu.Unlock()
		return errors.New("scheduler already started")
	}
	s.starting = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
	}()

	if !s.config.Enable {
		s.logger.Info("cron scheduler disabled")
		return nil
	}

	// 与一次性命令互斥：执行 run <task> / migration:* / --cmd 时不允许启动调度器
	if cmd, ok, err := resolveSchedulerCommand(); err != nil {
		s.logger.Error("cron scheduler skipped: resolve command failed", xlog.FieldErr(err))
		return nil
	} else if ok {
		s.logger.Info("cron scheduler skipped: command mode", zap.String("cmd", cmd))
		return nil
	}

	merged := s.mergeTasks()
	commands := make(map[string]struct{})
	for _, name := range registry.List() {
		commands[name] = struct{}{}
	}
	for name := range s.config.Tasks {
		if _, ok := merged[name]; !ok {
			s.logger.Error("cron task command not registered or restricted", zap.String("task", name))
		}
	}
	if err := s.prepareStore(merged, commands); err != nil {
		return err
	}

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errors.New("scheduler already stopped")
	}
	if s.store == nil {
		for name, task := range s.settings {
			if _, ok := merged[name]; ok {
				merged[name] = task
			}
		}
	}
	s.settings = merged
	s.cron = cron.New(cron.WithLogger(cron.DiscardLogger))
	parser := s.newParser()
	for name, task := range merged {
		if !task.enabled() {
			continue
		}
		schedule, err := parseTask(parser, task.Spec)
		if err != nil {
			s.logger.Error("cron task invalid", zap.String("task", name), zap.String("spec", task.Spec), xlog.FieldErr(err))
			continue
		}
		s.attachTaskLocked(name, schedule)
	}
	s.baseCtx, s.cancel = context.WithCancel(context.Background())
	s.cron.Start()
	s.started = true
	registered := len(s.entries)
	if s.store != nil {
		s.wg.Add(1)
		go s.maintain(s.baseCtx, s.store)
		if s.config.LogRetentionDays > 0 {
			s.wg.Add(1)
			go s.cleanup(s.baseCtx, s.store)
		}
	}
	s.mu.Unlock()

	if registered == 0 {
		s.logger.Info("cron scheduler started without tasks")
	} else {
		s.logger.Info("cron scheduler started", zap.Int("tasks", registered))
	}
	if s.config.ImmediatelyRun {
		s.immediatelyRun()
	}
	return nil
}

func parseTask(parser cron.Parser, spec string) (cron.Schedule, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, errors.New("spec is empty")
	}
	// robfig/cron v3.0.1 parsing assumes a space follows the timezone.
	if (strings.HasPrefix(spec, "TZ=") || strings.HasPrefix(spec, "CRON_TZ=")) && !strings.Contains(spec, " ") {
		return nil, errors.New("spec is missing a schedule after the timezone")
	}
	schedule, err := parser.Parse(spec)
	if err != nil {
		return nil, fmt.Errorf("spec invalid: %w", err)
	}
	return schedule, nil
}

// mergeTasks 合并两个任务来源：
//   - 代码通过 RegisterResident 注册的常驻任务（默认 spec，enable 默认启用）
//   - 配置 tasks.* 条目（TOML 或直接传入的 SchedulerConfig.Tasks）
//
// 同名时按字段级合并：TOML 的 spec 非空才覆盖代码默认，timeout/concurrent 写了才覆盖，
// enable = false 可单独关闭该任务；一次性命令的 TOML 条目仍按旧行为视为常驻任务。
func (s *Scheduler) mergeTasks() map[string]TaskConfig {
	residents := registry.residentSpecs()
	merged := make(map[string]TaskConfig, len(residents)+len(s.config.Tasks))

	for name, spec := range residents {
		merged[name] = TaskConfig{Spec: spec}
	}

	for name, task := range s.config.Tasks {
		if _, ok := registry.scheduledCommand(name, true, false); !ok {
			continue
		}
		if base, ok := merged[name]; ok {
			// 代码注册的常驻任务：字段级覆盖，空值回退代码默认
			if task.Spec != "" {
				base.Spec = task.Spec
			}
			base.Enable = task.Enable
			base.Concurrent = task.Concurrent
			base.Timeout = task.Timeout
			base.Distributed = task.Distributed
			merged[name] = base
			continue
		}
		// 纯 TOML 条目（含一次性命令补充为常驻）
		merged[name] = task
	}

	return merged
}

// immediatelyRun 异步立即触发每个已注册任务一次，受并发跳过规则约束
func (s *Scheduler) immediatelyRun() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, entry := range s.entries {
		go s.runTask(name, TaskTriggerImmediately, entry)
	}
}

// Stop 停止调度器：不再触发新任务，取消在跑任务的上下文，
// 最多等待 StopTimeout 后返回。
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if s.stopDone != nil {
		done := s.stopDone
		s.mu.Unlock()
		<-done
		return
	}
	if !s.started {
		if s.starting {
			s.stopped = true
		}
		s.mu.Unlock()
		return
	}
	s.stopped = true
	stopDone := make(chan struct{})
	s.stopDone = stopDone
	c := s.cron
	cancel := s.cancel
	s.mu.Unlock()
	defer close(stopDone)

	// 停止 cron 循环，不再产生新触发
	_ = c.Stop()
	// 取消在跑任务的上下文
	if cancel != nil {
		cancel()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		s.logger.Info("cron scheduler stopped")
	case <-time.After(s.config.StopTimeout):
		s.logger.Warn("cron scheduler stop timeout, some tasks still running",
			zap.Duration("stopTimeout", s.config.StopTimeout))
	}
}

// runTask 是 cron 和启动触发的同步入口。
func (s *Scheduler) runTask(name, trigger string, entry *scheduledTask) {
	_, _ = s.startRun(name, trigger, entry, false)
}

// RunOnceID 异步执行并返回可用于查看输出和取消的标识。
func (s *Scheduler) RunOnceID(name string) (string, error) {
	return s.startRun(name, TaskTriggerManual, nil, true)
}

func (s *Scheduler) startRun(name, trigger string, entry *scheduledTask, async bool) (string, error) {
	s.mu.Lock()
	if !s.started || s.stopped {
		s.mu.Unlock()
		return "", errors.New("cron scheduler not started")
	}
	if s.storeUnavailable {
		s.mu.Unlock()
		return "", errTaskStore
	}
	if trigger != TaskTriggerManual && (entry == nil || s.entries[name] != entry) {
		s.mu.Unlock()
		return "", errors.New("stale schedule")
	}
	task := s.settings[name]
	_, configured := s.config.Tasks[name]
	cmd, allowed := registry.scheduledCommand(name, configured, trigger == TaskTriggerManual)
	if !allowed {
		s.mu.Unlock()
		return "", fmt.Errorf("command not found or restricted: %s", name)
	}
	id := rand.Text()
	run := &activeRun{RunInfo: RunInfo{RunID: id, Task: name, Trigger: trigger, StartAt: time.Now()}, done: make(chan struct{})}
	if trigger == TaskTriggerCron && task.Distributed {
		run.slot = s.cron.Entry(entry.id).Prev.Unix()
		if run.slot <= 0 {
			run.slot = run.StartAt.Unix()
		}
	}
	skipped := (!task.Concurrent || task.Distributed) && s.running[name] > 0
	if !skipped {
		s.running[name]++
		run.ctx, run.cancel = context.WithCancel(s.baseCtx)
		run.ctx, run.output = withOutput(run.ctx)
		run.output.limit = s.config.MaxOutputSize
		s.active[id] = run
	}
	s.wg.Add(1)
	s.mu.Unlock()
	execute := func() {
		defer s.wg.Done()
		if skipped {
			s.recordLog(run, TaskStatusSkipped, "previous run still in progress")
			return
		}
		defer func() {
			run.cancel()
			s.mu.Lock()
			delete(s.active, id)
			s.running[name]--
			close(run.done)
			s.mu.Unlock()
		}()
		status, msg := s.executeRun(run, task, cmd)
		s.recordLog(run, status, msg)
	}
	if async {
		go execute()
	} else {
		execute()
	}
	return id, nil
}

// recordLog 记录最近一次执行结果并写入存储（未配置 store 时仅保留内存与文件日志）
func (s *Scheduler) recordLog(run *activeRun, status, errMsg string) {
	name, trigger, start := run.Task, run.Trigger, run.StartAt
	var output string
	var truncated bool
	if run.output != nil {
		output, truncated = run.output.snapshot(0)
	}
	end := time.Now()
	entry := TaskLog{
		RunID:           run.RunID,
		OutputTruncated: truncated,
		Task:            name,
		Status:          status,
		Trigger:         trigger,
		StartAt:         start.Unix(),
		EndAt:           end.Unix(),
		DurationMs:      end.Sub(start).Milliseconds(),
		Error:           errMsg,
		Output:          output,
		CreateAt:        end.Unix(),
	}

	// Keep the published snapshot immutable while GORM assigns an ID.
	snapshot := entry
	s.mu.Lock()
	s.lastResults[name] = &snapshot
	store := s.store
	s.mu.Unlock()

	if store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := store.AppendLog(ctx, &entry); err != nil {
		s.logger.Error("write worker task log failed",
			zap.String("task", name), xlog.FieldErr(err))
		return
	}
	s.mu.Lock()
	if s.lastResults[name] == &snapshot {
		s.lastResults[name] = &entry
	}
	s.mu.Unlock()
}

// Tasks 返回全部已注册命令及其调度信息（管理接口使用）
func (s *Scheduler) Tasks() []TaskInfo {
	residents := registry.residentSpecs()
	merged := s.mergeTasks()
	names := registry.List()
	sort.Strings(names)

	s.mu.Lock()
	defer s.mu.Unlock()
	nextByID := make(map[cron.EntryID]time.Time, len(s.entries))
	if s.cron != nil && !s.stopped {
		for _, entry := range s.cron.Entries() {
			nextByID[entry.ID] = entry.Next
		}
	}
	runs := make(map[string][]RunInfo)
	for _, run := range s.active {
		runs[run.Task] = append(runs[run.Task], run.RunInfo)
	}
	infos := make([]TaskInfo, 0, len(names))
	for _, name := range names {
		info := TaskInfo{
			Name:    name,
			Type:    TaskTypeOneShot,
			Enabled: false,
			Source:  TaskSourceCode,
		}
		_, isResident := residents[name]
		_, hasTOML := s.config.Tasks[name]
		if task, ok := merged[name]; ok {
			info.Type = TaskTypeResident
			switch {
			case isResident && hasTOML:
				info.Source = TaskSourceCodeTOML
			case hasTOML:
				info.Source = TaskSourceTOML
			}
			if current, ok := s.settings[name]; ok {
				task = current
			}
			info.Distributed = task.Distributed
			info.Spec = task.Spec
			info.Enabled = task.enabled()
			info.Concurrent = task.Concurrent
			if task.Timeout > 0 {
				info.Timeout = task.Timeout.String()
			}
		}
		_, scheduled := merged[name]
		_, info.Manual = registry.scheduledCommand(name, hasTOML, true)
		info.State = "idle"
		if entry := s.entries[name]; scheduled && entry != nil {
			next := nextByID[entry.id]
			if !next.IsZero() {
				info.NextRunAt = &next
			}
		} else if scheduled {
			info.State = "paused"
			if info.Enabled {
				info.State = "invalid"
			}
		}
		if s.storeUnavailable {
			info.State = "unavailable"
		}
		info.Runs = runs[name]
		if len(info.Runs) > 0 {
			info.State = "running"
		}
		if lr, ok := s.lastResults[name]; ok {
			snapshot := *lr
			info.LastRun = &snapshot
		}
		infos = append(infos, info)
	}
	return infos
}

// SetEnabled 启用或暂停常驻任务。
func (s *Scheduler) SetEnabled(name string, enabled bool) error {
	return s.UpdateTask(context.Background(), name, TaskUpdate{Enabled: &enabled})
}

// UpdateTask 保存常驻任务的调度设置，并将修改应用到当前调度器。
func (s *Scheduler) UpdateTask(ctx context.Context, name string, update TaskUpdate) error {
	if !s.config.Enable {
		return errors.New("cron scheduler disabled")
	}
	if update.Spec == nil && update.Enabled == nil && update.Concurrent == nil {
		return errors.New("spec, enabled, or concurrent is required")
	}

	s.controlMu.Lock()
	defer s.controlMu.Unlock()

	task, ok := s.mergeTasks()[name]
	if _, registered := registry.Get(name); !ok || !registered {
		return fmt.Errorf("task is not schedulable: %s", name)
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errors.New("cron scheduler stopped")
	}
	started := s.started
	if current, ok := s.settings[name]; ok {
		task = current
	}
	if started {
		s.wg.Add(1)
		defer s.wg.Done()
	}
	s.mu.Unlock()

	if !started {
		if _, ok, err := resolveSchedulerCommand(); err != nil {
			return fmt.Errorf("resolve command: %w", err)
		} else if ok {
			return errors.New("cron scheduler unavailable in command mode")
		}
	}

	store := s.initStore()
	if s.config.Store != "" && store == nil && s.config.StoreFailurePolicy != "memory" {
		return fmt.Errorf("%w: configured datasource %q is unavailable", errTaskStore, s.config.Store)
	}
	previousSpec := task.Spec
	if store != nil {
		state, err := store.loadTask(ctx, name)
		switch {
		case err == nil:
			task = state.apply(task)
		case !errors.Is(err, gorm.ErrRecordNotFound):
			return fmt.Errorf("%w: load settings: %w", errTaskStore, err)
		}
	}

	if update.Spec != nil {
		task.Spec = strings.TrimSpace(*update.Spec)
	}
	if update.Enabled != nil {
		enabled := *update.Enabled
		task.Enable = &enabled
	}
	if update.Concurrent != nil {
		task.Concurrent = *update.Concurrent
	}
	var schedule cron.Schedule
	if task.enabled() || update.Spec != nil {
		var err error
		schedule, err = parseTask(s.newParser(), task.Spec)
		if err != nil {
			return fmt.Errorf("task %s: %w", name, err)
		}
	}

	if store != nil {
		if err := store.saveTask(ctx, name, task, &update); err != nil {
			return fmt.Errorf("%w: save settings: %w", errTaskStore, err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.settings[name] = task
	if !started || s.stopped {
		return nil
	}
	if !task.enabled() || previousSpec != task.Spec {
		s.detachTaskLocked(name)
	}
	if task.enabled() && s.entries[name] == nil {
		s.attachTaskLocked(name, schedule)
	}
	return nil
}

// attachTaskLocked adds a task to the running cron loop with mu held.
func (s *Scheduler) attachTaskLocked(name string, schedule cron.Schedule) {
	entry := &scheduledTask{}
	if delay, ok := schedule.(cron.ConstantDelaySchedule); ok && s.settings[name].Distributed {
		schedule = alignedInterval(delay.Delay)
	}
	entry.id = s.cron.Schedule(schedule, cron.FuncJob(func() {
		s.runTask(name, TaskTriggerCron, entry)
	}))
	s.entries[name] = entry
	s.logger.Info("cron task scheduled", zap.String("task", name), zap.String("spec", s.settings[name].Spec))
}

// detachTaskLocked removes a task from the running cron loop with mu held.
func (s *Scheduler) detachTaskLocked(name string) {
	entry, exists := s.entries[name]
	if !exists {
		return
	}
	s.cron.Remove(entry.id)
	delete(s.entries, name)
}

// RunOnce 手动触发允许后台执行的命令。
func (s *Scheduler) RunOnce(name string) error {
	_, err := s.RunOnceID(name)
	return err
}

// Logs 分页查询任务执行日志；存储尚未初始化时返回空结果。
func (s *Scheduler) Logs(ctx context.Context, q LogQuery) ([]TaskLog, int64, error) {
	store := s.getStore()
	if store == nil {
		return []TaskLog{}, 0, nil
	}
	return store.QueryLogs(ctx, q)
}

// 调度器全局实例与生命周期钩子
var (
	schedulerMu      sync.Mutex
	defaultScheduler *Scheduler
)

// DefaultScheduler 返回由生命周期钩子创建的全局调度器，尚未启动时返回 nil
func DefaultScheduler() *Scheduler {
	schedulerMu.Lock()
	defer schedulerMu.Unlock()
	return defaultScheduler
}

// setDefaultScheduler 替换全局调度器，仅供测试使用
func setDefaultScheduler(s *Scheduler) (restore func()) {
	schedulerMu.Lock()
	old := defaultScheduler
	defaultScheduler = s
	schedulerMu.Unlock()
	return func() {
		schedulerMu.Lock()
		defaultScheduler = old
		schedulerMu.Unlock()
	}
}

func init() {
	// 应用启动前启动常驻调度器。
	hooks.Register(hooks.Stage_BeforeRun, func() {
		schedulerMu.Lock()
		defer schedulerMu.Unlock()
		if defaultScheduler != nil && defaultScheduler.isRunning() {
			return
		}
		defaultScheduler = nil
		scheduler := NewScheduler(SchedulerConfigFromConf())
		if err := scheduler.Start(); err != nil {
			xlog.Jupiter().Error("cron scheduler start failed", xlog.FieldErr(err))
			return
		}
		if scheduler.isRunning() {
			defaultScheduler = scheduler
		}
	})
}
