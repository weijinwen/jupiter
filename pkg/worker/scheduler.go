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
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/hooks"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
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
	// Store 任务日志与启停状态使用的 gorm 数据源名（[jupiter.database.<name>]）；
	// 为空时不落库，启停状态仅保留在内存中
	Store string `json:"store" toml:"store"`
	// TablePrefix 日志表与状态表的表名前缀，默认 m_
	TablePrefix string `json:"tablePrefix" toml:"tablePrefix"`
	// Tasks 任务名（即 worker 命令名）到调度配置的映射
	Tasks map[string]TaskConfig `json:"tasks" toml:"tasks"`
}

// TaskConfig 单个常驻任务的调度配置
type TaskConfig struct {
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

// TaskInfo 调度任务信息，供管理接口展示
type TaskInfo struct {
	Name       string   `json:"name"`
	Type       string   `json:"type"` // resident=可常驻调度, oneshot=一次性命令
	Enabled    bool     `json:"enabled"`
	Spec       string   `json:"spec"`
	Concurrent bool     `json:"concurrent"`
	Timeout    string   `json:"timeout"`
	Source     string   `json:"source"` // code / toml / code+toml
	LastRun    *TaskLog `json:"last_run,omitempty"`
}

// DefaultSchedulerConfig 返回调度器默认配置
func DefaultSchedulerConfig() *SchedulerConfig {
	return &SchedulerConfig{
		StopTimeout: defaultStopTimeout,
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

	// controlMu serializes startup and task state updates, including persistence.
	controlMu sync.Mutex
	mu        sync.Mutex
	cron      *cron.Cron
	locks     map[string]*sync.Mutex
	entries   map[string]cron.EntryID
	tasks     map[string]TaskConfig
	// dbStates 从存储加载的任务级启停状态（优先级高于代码/TOML 默认值）
	dbStates map[string]bool
	// store 日志与启停状态存储，nil 表示未配置数据源（内存态）
	store      *taskStore
	storeTried bool
	baseCtx    context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	starting   bool
	started    bool
	stopped    bool
	stopDone   chan struct{}
	// lastResults 各任务最近一次执行结果
	lastResults map[string]*TaskLog
}

// NewScheduler 创建调度器，不启动
func NewScheduler(config *SchedulerConfig) *Scheduler {
	if config == nil {
		config = DefaultSchedulerConfig()
	}
	if config.StopTimeout <= 0 {
		config.StopTimeout = defaultStopTimeout
	}
	return &Scheduler{
		config:      config,
		logger:      xlog.Jupiter(),
		locks:       make(map[string]*sync.Mutex),
		entries:     make(map[string]cron.EntryID),
		tasks:       make(map[string]TaskConfig),
		dbStates:    make(map[string]bool),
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

// initStore initializes storage for Start or SetEnabled with controlMu held.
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
		s.logger.Error("init worker task store failed, fallback to memory mode",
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

	parser := s.newParser()
	c := cron.New(cron.WithLogger(cron.DiscardLogger))

	// 加载存储中的启停状态，并合并启动前通过 SetEnabled 设置的内存状态（内存优先）
	states := s.loadDBStates()
	for k, v := range s.currentStates() {
		states[k] = v
	}

	merged := s.mergeTasks()
	locks := make(map[string]*sync.Mutex, len(merged))
	entries := make(map[string]cron.EntryID, len(merged))
	registeredTasks := make(map[string]TaskConfig, len(merged))
	registered := 0
	for name, task := range merged {
		if !effectiveEnabled(name, task, states) {
			s.logger.Info("cron task disabled", zap.String("task", name))
			continue
		}
		schedule, err := parseTask(parser, name, task)
		if err != nil {
			s.logger.Error("cron task invalid", zap.String("task", name), zap.String("spec", task.Spec), xlog.FieldErr(err))
			continue
		}

		entryID := c.Schedule(schedule, cron.FuncJob(func() {
			s.runTask(name, task, TaskTriggerCron)
		}))
		locks[name] = &sync.Mutex{}
		entries[name] = entryID
		registeredTasks[name] = task
		registered++
		s.logger.Info("cron task registered",
			zap.String("task", name), zap.String("spec", task.Spec))
	}

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errors.New("scheduler already stopped")
	}
	s.cron = c
	s.locks = locks
	s.entries = entries
	s.tasks = registeredTasks
	s.dbStates = states
	s.baseCtx, s.cancel = context.WithCancel(context.Background())
	c.Start()
	s.started = true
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

// parseTask 校验任务命令并解析调度表达式。
func parseTask(parser cron.Parser, name string, task TaskConfig) (cron.Schedule, error) {
	if _, ok := registry.Get(name); !ok {
		return nil, errors.New("command not registered")
	}
	if task.Spec == "" {
		return nil, errors.New("spec is empty")
	}
	schedule, err := parser.Parse(task.Spec)
	if err != nil {
		return nil, fmt.Errorf("spec invalid: %w", err)
	}
	return schedule, nil
}

// loadDBStates 从存储加载任务启停状态；存储不可用时返回空 map
func (s *Scheduler) loadDBStates() map[string]bool {
	store := s.initStore()
	if store == nil {
		return map[string]bool{}
	}
	states, err := store.LoadStates(context.Background())
	if err != nil {
		s.logger.Error("load worker task states failed", xlog.FieldErr(err))
		return map[string]bool{}
	}
	return states
}

// currentStates 返回当前生效的任务级启停状态副本（内存态 + 已加载的存储状态）
func (s *Scheduler) currentStates() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	states := make(map[string]bool, len(s.dbStates))
	for k, v := range s.dbStates {
		states[k] = v
	}
	return states
}

// effectiveEnabled 计算任务最终是否启用：存储状态优先，其次代码/TOML 默认值
func effectiveEnabled(name string, task TaskConfig, states map[string]bool) bool {
	if v, ok := states[name]; ok {
		return v
	}
	return task.enabled()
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
		if base, ok := merged[name]; ok {
			// 代码注册的常驻任务：字段级覆盖，空值回退代码默认
			if task.Spec != "" {
				base.Spec = task.Spec
			}
			base.Enable = task.Enable
			base.Concurrent = task.Concurrent
			base.Timeout = task.Timeout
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
	tasks := make(map[string]TaskConfig, len(s.tasks))
	for name, task := range s.tasks {
		tasks[name] = task
	}
	s.mu.Unlock()

	for name, task := range tasks {
		go s.runTask(name, task, TaskTriggerImmediately)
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

// runTask 执行一次任务，处理并发跳过、超时、panic 与上下文取消，并记录执行日志
func (s *Scheduler) runTask(name string, task TaskConfig, trigger string) {
	start := time.Now()

	s.mu.Lock()
	if !s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	if _, scheduled := s.entries[name]; trigger != TaskTriggerManual && !scheduled {
		s.mu.Unlock()
		return
	}
	baseCtx := s.baseCtx
	lock := s.locks[name]
	if lock == nil {
		// 手动触发的一次性命令等未挂 cron 的任务：按需创建锁
		lock = &sync.Mutex{}
		if s.locks == nil {
			s.locks = make(map[string]*sync.Mutex)
		}
		s.locks[name] = lock
	}
	// 与 stopped 检查同锁 Add，避免 Stop 的 Wait 与 Add 竞争
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()

	if !task.Concurrent {
		if !lock.TryLock() {
			s.logger.Warn("cron task skipped: previous run still in progress", zap.String("task", name))
			s.recordLog(name, trigger, TaskStatusSkipped, start, "previous run still in progress", "")
			return
		}
		defer lock.Unlock()
	}

	ctx := baseCtx
	if ctx == nil {
		ctx = context.Background()
	}
	if task.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, task.Timeout)
		defer cancel()
	}
	// 注入输出采集器：任务内通过 worker.Output(ctx) 写入的内容随执行日志落库
	ctx, output := withOutput(ctx)

	status := TaskStatusSuccess
	errMsg := ""
	func() {
		defer func() {
			if r := recover(); r != nil {
				status = TaskStatusPanic
				errMsg = fmt.Sprint(r)
				s.logger.Error("cron task panic",
					zap.String("task", name), zap.Any("panic", r), zap.ByteString("stack", debug.Stack()))
			}
		}()

		if err := registry.Execute(ctx, name); err != nil {
			errMsg = err.Error()
			status = TaskStatusFailed
			if task.Timeout > 0 && (errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)) {
				status = TaskStatusTimeout
			}
			// registry.Execute 已记录失败日志，这里补充任务名与调度上下文
			s.logger.Error("cron task run failed", zap.String("task", name), xlog.FieldErr(err))
		}
	}()

	s.recordLog(name, trigger, status, start, errMsg, output.String())
}

// recordLog 记录最近一次执行结果并写入存储（未配置 store 时仅保留内存与文件日志）
func (s *Scheduler) recordLog(name, trigger, status string, start time.Time, errMsg, output string) {
	end := time.Now()
	entry := TaskLog{
		Task:       name,
		Status:     status,
		Trigger:    trigger,
		StartAt:    start.Unix(),
		EndAt:      end.Unix(),
		DurationMs: end.Sub(start).Milliseconds(),
		Error:      errMsg,
		Output:     output,
		CreateAt:   end.Unix(),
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
	if err := store.AppendLog(context.Background(), &entry); err != nil {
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
	states := s.currentStates()
	s.mu.Lock()
	lastResults := make(map[string]*TaskLog, len(s.lastResults))
	for k, v := range s.lastResults {
		lastResults[k] = v
	}
	s.mu.Unlock()

	residents := registry.residentSpecs()
	merged := s.mergeTasks()
	names := registry.List()
	sort.Strings(names)

	infos := make([]TaskInfo, 0, len(names))
	for _, name := range names {
		info := TaskInfo{
			Name:    name,
			Type:    TaskTypeOneShot,
			Enabled: false,
			Source:  TaskSourceCode,
		}
		codeSpec, isResident := residents[name]
		tomlCfg, hasTOML := s.config.Tasks[name]

		switch {
		case isResident:
			info.Type = TaskTypeResident
			info.Spec = codeSpec
			info.Source = TaskSourceCode
			if hasTOML {
				info.Source = TaskSourceCodeTOML
				if tomlCfg.Spec != "" {
					info.Spec = tomlCfg.Spec
				}
			}
		case hasTOML:
			// 一次性命令通过 TOML 补充为常驻任务
			info.Type = TaskTypeResident
			info.Spec = tomlCfg.Spec
			info.Source = TaskSourceTOML
		}

		if info.Type == TaskTypeResident {
			task := merged[name]
			info.Enabled = effectiveEnabled(name, task, states)
			info.Concurrent = task.Concurrent
			if task.Timeout > 0 {
				info.Timeout = task.Timeout.String()
			}
		}
		if lr, ok := lastResults[name]; ok {
			snapshot := *lr
			info.LastRun = &snapshot
		}
		infos = append(infos, info)
	}
	return infos
}

// SetEnabled 开启或关闭某个可调度任务：更新存储状态（若已配置 store）并立即生效。
// 任务必须是常驻任务（RegisterResident 注册或 TOML tasks.* 配置），一次性命令不可切换。
func (s *Scheduler) SetEnabled(name string, enabled bool) error {
	if !s.config.Enable {
		return errors.New("cron scheduler disabled")
	}

	s.controlMu.Lock()
	defer s.controlMu.Unlock()

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errors.New("cron scheduler stopped")
	}
	started := s.started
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

	merged := s.mergeTasks()
	task, ok := merged[name]
	if !ok {
		return fmt.Errorf("task is not schedulable: %s", name)
	}

	var schedule cron.Schedule
	if enabled {
		var err error
		schedule, err = parseTask(s.newParser(), name, task)
		if err != nil {
			return fmt.Errorf("task %s: %w", name, err)
		}
	}

	store := s.initStore()
	if store != nil {
		if err := store.SaveState(context.Background(), name, enabled); err != nil {
			return fmt.Errorf("save task state failed: %w", err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.dbStates[name] = enabled
	if !started || s.stopped {
		return nil
	}
	if enabled {
		s.attachTaskLocked(name, task, schedule)
	} else {
		s.detachTaskLocked(name)
	}
	return nil
}

// attachTaskLocked adds a task to the running cron loop with mu held.
func (s *Scheduler) attachTaskLocked(name string, task TaskConfig, schedule cron.Schedule) {
	if _, exists := s.entries[name]; exists {
		return
	}

	entryID := s.cron.Schedule(schedule, cron.FuncJob(func() {
		s.runTask(name, task, TaskTriggerCron)
	}))
	if s.locks[name] == nil {
		s.locks[name] = &sync.Mutex{}
	}
	s.entries[name] = entryID
	s.tasks[name] = task
	s.logger.Info("cron task enabled", zap.String("task", name), zap.String("spec", task.Spec))
}

// detachTaskLocked removes a task from the running cron loop with mu held.
func (s *Scheduler) detachTaskLocked(name string) {
	entryID, exists := s.entries[name]
	if !exists {
		return
	}
	s.cron.Remove(entryID)
	delete(s.entries, name)
	delete(s.tasks, name)
	s.logger.Info("cron task disabled", zap.String("task", name))
}

// RunOnce 手动触发任意已注册命令一次（异步执行，立即返回）。
// 遵循并发跳过规则；禁用中的任务也可触发；日志 trigger=manual。
func (s *Scheduler) RunOnce(name string) error {
	if _, ok := registry.Get(name); !ok {
		return fmt.Errorf("command not found: %s", name)
	}
	if !s.isRunning() {
		return errors.New("cron scheduler not started")
	}

	merged := s.mergeTasks()
	task := merged[name] // 未在调度配置中的一次性命令取零值（不并发、不限时）
	go s.runTask(name, task, TaskTriggerManual)
	return nil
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
