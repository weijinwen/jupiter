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
	"maps"
	"sync"
	"time"

	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
)

var (
	// 全局注册表
	registry = &commandRegistry{
		commands:  make(map[string]Command),
		residents: make(map[string]TaskConfig),
	}
)

// Command 命令接口
type Command interface {
	// Name 命令名称
	Name() string
	// Run 执行命令，传入上下文支持超时控制
	Run(ctx context.Context) error
}

// CommandFunc 函数类型命令适配器
type CommandFunc func(ctx context.Context) error

func (f CommandFunc) Name() string {
	return "anonymous"
}

func (f CommandFunc) Run(ctx context.Context) error {
	return f(ctx)
}

// commandRegistry 命令注册表
type commandRegistry struct {
	mu       sync.RWMutex
	commands map[string]Command
	// residents 记录常驻命令的默认表达式和展示信息。
	residents map[string]TaskConfig
	manual    map[string]bool
	cliOnly   map[string]bool
}

// Register 注册命令（支持重复注册，后面的覆盖前面的）。
// 同名命令再次注册为一次性命令时会清除之前的常驻标记。
func (r *commandRegistry) Register(cmd Command) {
	r.mu.Lock()
	defer r.mu.Unlock()
	name := cmd.Name()
	r.commands[name] = cmd
	delete(r.manual, name)
	delete(r.cliOnly, name)
	delete(r.residents, name)
}

// RegisterResident 注册常驻内存调度的命令，spec 为默认的 cron 表达式或 @every。
// spec 为空时等同注册为一次性命令；同名命令后注册的覆盖前面的。
func (r *commandRegistry) RegisterResident(cmd Command, spec string, opts ...ResidentOption) {
	task := TaskConfig{Spec: spec}
	for _, opt := range opts {
		if opt != nil {
			opt(&task)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	name := cmd.Name()
	r.commands[name] = cmd
	delete(r.manual, name)
	delete(r.cliOnly, name)
	if spec == "" {
		delete(r.residents, name)
		return
	}
	if r.residents == nil {
		r.residents = make(map[string]TaskConfig)
	}
	r.residents[name] = task
}

func (r *commandRegistry) residentTasks() map[string]TaskConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return maps.Clone(r.residents)
}

// residentSpecs 返回常驻调度命令的默认 spec 副本
func (r *commandRegistry) residentSpecs() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	specs := make(map[string]string, len(r.residents))
	for name, spec := range r.residents {
		specs[name] = spec.Spec
	}
	return specs
}

// RegisterFunc 注册函数命令
func (r *commandRegistry) RegisterFunc(name string, fn func(ctx context.Context) error) {
	r.Register(&namedCommand{
		name: name,
		fn:   fn,
	})
}

// Get 获取命令
func (r *commandRegistry) Get(name string) (Command, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	cmd, ok := r.commands[name]
	return cmd, ok
}

// List 列出所有已注册命令
func (r *commandRegistry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.commands))
	for name := range r.commands {
		names = append(names, name)
	}
	return names
}

// Execute 执行指定命令
func (r *commandRegistry) Execute(ctx context.Context, name string) error {
	cmd, ok := r.Get(name)
	if !ok {
		return fmt.Errorf("command not found: %s", name)
	}

	return executeCommand(ctx, name, cmd)
}

func executeCommand(ctx context.Context, name string, cmd Command) error {
	start := time.Now()
	xlog.Jupiter().Info("command start", zap.String("name", name))

	err := cmd.Run(ctx)

	duration := time.Since(start)
	if err != nil {
		xlog.Jupiter().Error("command failed",
			zap.String("name", name),
			zap.Duration("duration", duration),
			zap.Error(err))
		return err
	}

	xlog.Jupiter().Info("command success",
		zap.String("name", name),
		zap.Duration("duration", duration))

	return nil
}

// namedCommand 带名称的命令
type namedCommand struct {
	name string
	fn   func(ctx context.Context) error
}

func (c *namedCommand) Name() string {
	return c.name
}

func (c *namedCommand) Run(ctx context.Context) error {
	return c.fn(ctx)
}

// ============ 公开函数 ===========

// RegisterManual 允许一次性命令通过调度器手动触发。
func RegisterManual(cmd Command) { registry.registerRestricted(cmd, false) }

// RegisterCLI 注册仅可通过命令行或显式 Execute 调用的命令，配置不能将其加入调度。
func RegisterCLI(name string, fn func(context.Context) error) {
	registry.registerRestricted(&namedCommand{name: name, fn: fn}, true)
}

func (r *commandRegistry) registerRestricted(cmd Command, cli bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.manual == nil {
		r.manual = make(map[string]bool)
	}
	if r.cliOnly == nil {
		r.cliOnly = make(map[string]bool)
	}
	name := cmd.Name()
	r.commands[name] = cmd
	delete(r.residents, name)
	r.manual[name], r.cliOnly[name] = !cli, cli
}

// 同一把锁内检查权限并取出命令，防止执行时被替换。
func (r *commandRegistry) scheduledCommand(name string, configured, manual bool) (Command, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	cmd, ok := r.commands[name]
	// 注册可在启动后被覆盖，不能把旧的调度器快照当作新命令的授权。
	_, resident := r.residents[name]
	return cmd, ok && !r.cliOnly[name] && (configured || resident || (manual && r.manual[name]))
}

// Register 注册命令（包级快捷函数）
func Register(cmd Command) {
	registry.Register(cmd)
}

// RegisterResident 注册常驻内存调度的命令，spec 为默认的 cron 表达式或 @every。
// 配置 [jupiter.cron.worker] enable = true 时，注册的常驻任务会自动被调度；
// TOML 中同名 tasks.<命令名> 可覆盖 spec/timeout/concurrent/enable。
// spec 为空时等同注册为一次性命令。
func RegisterResident(cmd Command, spec string, opts ...ResidentOption) {
	registry.RegisterResident(cmd, spec, opts...)
}

// ResidentOption 为常驻任务设置展示信息。
type ResidentOption func(*TaskConfig)

func WithDisplayName(name string) ResidentOption { return func(c *TaskConfig) { c.DisplayName = name } }
func WithDescription(description string) ResidentOption {
	return func(c *TaskConfig) { c.Description = description }
}
func WithGroup(group string) ResidentOption { return func(c *TaskConfig) { c.Group = group } }

// RegisterFunc 注册函数命令
func RegisterFunc(name string, fn func(ctx context.Context) error) {
	registry.RegisterFunc(name, fn)
}

// Execute 执行命令
func Execute(ctx context.Context, name string) error {
	return registry.Execute(ctx, name)
}

// List 列出所有命令
func List() []string {
	return registry.List()
}

// ============ 增强功能 ============

// WithTimeout 包装命令，添加超时控制
func WithTimeout(cmd Command, timeout time.Duration) Command {
	return &timeoutCommand{
		Command: cmd,
		timeout: timeout,
	}
}

type timeoutCommand struct {
	Command
	timeout time.Duration
}

func (c *timeoutCommand) Run(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.Command.Run(ctx)
}

// Chain 链式执行多个命令
func Chain(cmds ...Command) Command {
	return &chainCommand{commands: cmds}
}

type chainCommand struct {
	commands []Command
}

func (c *chainCommand) Name() string {
	return "chain"
}

func (c *chainCommand) Run(ctx context.Context) error {
	for _, cmd := range c.commands {
		if err := cmd.Run(ctx); err != nil {
			return fmt.Errorf("chain failed at %s: %w", cmd.Name(), err)
		}
	}
	return nil
}

// ErrStopChain 停止链式执行的错误
var ErrStopChain = errors.New("stop chain execution")

// ChainWithStop 链式执行，支持中途停止
func ChainWithStop(cmds ...Command) Command {
	return &chainCommandWithStop{commands: cmds}
}

type chainCommandWithStop struct {
	commands []Command
}

func (c *chainCommandWithStop) Name() string {
	return "chain-with-stop"
}

func (c *chainCommandWithStop) Run(ctx context.Context) error {
	for _, cmd := range c.commands {
		if err := cmd.Run(ctx); err != nil {
			if errors.Is(err, ErrStopChain) {
				return nil // 正常停止
			}
			return fmt.Errorf("chain failed at %s: %w", cmd.Name(), err)
		}
	}
	return nil
}
