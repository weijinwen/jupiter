package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/weijinwen/jupiter/pkg/conf"
	"gorm.io/gorm"
)

// boolPtr 返回 bool 指针，便于构造任务级 enable
func boolPtr(b bool) *bool { return &b }

// farSpec 一个不会在测试期间触发的表达式（1 月 1 日 0 点）
const farSpec = "0 0 1 1 *"

// waitFor 在超时时间内等待条件成立
func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v: %s", timeout, msg)
}

// withNoCommand 让调度器启动时视为非命令模式（serve/无子命令）
func withNoCommand(t *testing.T) {
	t.Helper()
	old := resolveSchedulerCommand
	resolveSchedulerCommand = func() (string, bool, error) { return "", false, nil }
	t.Cleanup(func() { resolveSchedulerCommand = old })
}

// startScheduler 启动调度器并在测试结束时停止
func startScheduler(t *testing.T, cfg *SchedulerConfig) *Scheduler {
	t.Helper()
	s := NewScheduler(cfg)
	require.NoError(t, s.Start())
	t.Cleanup(s.Stop)
	return s
}

func TestSchedulerStartDisabled(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	var calls int32
	RegisterFunc("t1", func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	})

	s := startScheduler(t, &SchedulerConfig{
		Enable:         false,
		ImmediatelyRun: true,
		Tasks:          map[string]TaskConfig{"t1": {Spec: farSpec}},
	})
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(0), atomic.LoadInt32(&calls))
	assert.False(t, s.started)
}

func TestSchedulerStartWithCommand(t *testing.T) {
	resetRegistry(t)

	var calls int32
	RegisterFunc("t1", func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	})

	// 模拟 run <task> 命令模式
	old := resolveSchedulerCommand
	resolveSchedulerCommand = func() (string, bool, error) { return "t1", true, nil }
	defer func() { resolveSchedulerCommand = old }()

	s := startScheduler(t, &SchedulerConfig{
		Enable:         true,
		ImmediatelyRun: true,
		Tasks:          map[string]TaskConfig{"t1": {Spec: farSpec}},
	})
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(0), atomic.LoadInt32(&calls))
	assert.False(t, s.started)
}

func TestSchedulerImmediatelyRun(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	done := make(chan struct{}, 1)
	RegisterFunc("imm", func(ctx context.Context) error {
		select {
		case done <- struct{}{}:
		default:
		}
		return nil
	})

	// 表达式不会在测试期间到点，只有 immediatelyRun 能立即执行
	startScheduler(t, &SchedulerConfig{
		Enable:         true,
		ImmediatelyRun: true,
		Tasks:          map[string]TaskConfig{"imm": {Spec: farSpec}},
	})

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("immediatelyRun did not trigger task")
	}
}

func TestSchedulerSpecEveryRegistered(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	RegisterFunc("every", func(ctx context.Context) error { return nil })

	s := startScheduler(t, &SchedulerConfig{
		Enable: true,
		Tasks:  map[string]TaskConfig{"every": {Spec: "@every 10s"}},
	})
	assert.Contains(t, s.entries, "every")
	assert.Len(t, s.cron.Entries(), 1)
}

func TestSchedulerWithSeconds(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	var calls int32
	RegisterFunc("sec", func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	})

	// 6 段表达式在 withSeconds=false 时非法，不应注册成功
	s := startScheduler(t, &SchedulerConfig{
		Enable:      true,
		WithSeconds: false,
		Tasks:       map[string]TaskConfig{"sec": {Spec: "* * * * * *"}},
	})
	assert.Empty(t, s.entries, "6-field spec should be rejected without withSeconds")
	assert.Equal(t, int32(0), atomic.LoadInt32(&calls))

	// withSeconds=true 时合法，且每秒触发
	startScheduler(t, &SchedulerConfig{
		Enable:      true,
		WithSeconds: true,
		Tasks:       map[string]TaskConfig{"sec": {Spec: "* * * * * *", Concurrent: true}},
	})
	waitFor(t, 3*time.Second, func() bool { return atomic.LoadInt32(&calls) >= 1 }, "6-field spec should trigger")
}

func TestSchedulerSkipOverlapAndConcurrent(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	// 跳过重叠：任务阻塞期间再次触发应被跳过
	release := make(chan struct{})
	var calls int32
	RegisterFunc("skip", func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		<-release
		return nil
	})

	s := startScheduler(t, &SchedulerConfig{
		Enable: true,
		Tasks:  map[string]TaskConfig{"skip": {Spec: farSpec}},
	})
	done := make(chan struct{})
	go func() {
		s.runTask("skip", TaskTriggerManual, nil)
		close(done)
	}()
	waitFor(t, time.Second, func() bool { return atomic.LoadInt32(&calls) == 1 }, "first run")
	// 第二次触发（模拟 cron 到点）应被跳过
	s.runTask("skip", TaskTriggerManual, nil)
	assert.Equal(t, int32(1), atomic.LoadInt32(&calls), "overlapping trigger should be skipped")
	close(release)
	<-done

	// 放开并发：同一任务可同时运行多个实例
	release2 := make(chan struct{})
	var running int32
	var maxRunning int32
	RegisterFunc("concurrent", func(ctx context.Context) error {
		cur := atomic.AddInt32(&running, 1)
		for {
			old := atomic.LoadInt32(&maxRunning)
			if cur <= old || atomic.CompareAndSwapInt32(&maxRunning, old, cur) {
				break
			}
		}
		<-release2
		atomic.AddInt32(&running, -1)
		return nil
	})

	s2 := startScheduler(t, &SchedulerConfig{
		Enable: true,
		Tasks:  map[string]TaskConfig{"concurrent": {Spec: farSpec}},
	})
	require.NoError(t, s2.UpdateTask(context.Background(), "concurrent", TaskUpdate{Concurrent: boolPtr(true)}))
	var wg sync.WaitGroup
	defer func() {
		close(release2)
		wg.Wait()
	}()
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s2.runTask("concurrent", TaskTriggerManual, nil)
		}()
	}
	waitFor(t, time.Second, func() bool { return atomic.LoadInt32(&maxRunning) == 3 }, "concurrent runs")

	require.NoError(t, s2.UpdateTask(context.Background(), "concurrent", TaskUpdate{Concurrent: boolPtr(false)}))
	skipped := make(chan struct{})
	go func() {
		s2.runTask("concurrent", TaskTriggerManual, nil)
		close(skipped)
	}()
	select {
	case <-skipped:
		assert.Equal(t, TaskStatusSkipped, s2.Tasks()[0].LastRun.Status)
	case <-time.After(time.Second):
		t.Fatal("serial mode should skip while previous parallel runs are still active")
	}
}

func TestSchedulerPanicRecover(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	var calls int32
	RegisterFunc("panic", func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		panic("boom")
	})

	s := startScheduler(t, &SchedulerConfig{
		Enable: true,
		Tasks:  map[string]TaskConfig{"panic": {Spec: farSpec}},
	})

	// panic 被 recover，调用不崩溃，后续仍能继续执行
	assert.NotPanics(t, func() {
		s.runTask("panic", TaskTriggerManual, nil)
		s.runTask("panic", TaskTriggerManual, nil)
	})
	assert.Equal(t, int32(2), atomic.LoadInt32(&calls))
}

func TestSchedulerTimeout(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	canceled := make(chan struct{}, 1)
	RegisterFunc("slow", func(ctx context.Context) error {
		<-ctx.Done()
		select {
		case canceled <- struct{}{}:
		default:
		}
		return ctx.Err()
	})

	s := startScheduler(t, &SchedulerConfig{
		Enable: true,
		Tasks:  map[string]TaskConfig{"slow": {Spec: farSpec, Timeout: 30 * time.Millisecond}},
	})
	s.runTask("slow", TaskTriggerManual, nil)

	select {
	case <-canceled:
	default:
		t.Fatal("task context should be canceled by timeout")
	}
}

func TestSchedulerInvalidConfigSkipped(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	var calls int32
	RegisterFunc("good", func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	})

	s := startScheduler(t, &SchedulerConfig{
		Enable:         true,
		ImmediatelyRun: true,
		Tasks: map[string]TaskConfig{
			"missing":   {Spec: "@every 10s"},      // 未注册命令
			"good":      {Spec: "@every 10s"},      // 正常
			"emptyname": {Spec: ""},                // 空 spec
			"bad":       {Spec: "not a cron spec"}, // 非法表达式
		},
	})

	waitFor(t, time.Second, func() bool { return atomic.LoadInt32(&calls) >= 1 }, "valid task should run")
	assert.Contains(t, s.entries, "good")
	assert.NotContains(t, s.entries, "missing")
	assert.NotContains(t, s.entries, "emptyname")
	assert.NotContains(t, s.entries, "bad")
}

func TestSchedulerTaskDisabled(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	var calls int32
	RegisterFunc("off", func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	})

	s := startScheduler(t, &SchedulerConfig{
		Enable:         true,
		ImmediatelyRun: true,
		Tasks: map[string]TaskConfig{
			"off": {Spec: farSpec, Enable: boolPtr(false)},
		},
	})

	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(0), atomic.LoadInt32(&calls))
	assert.NotContains(t, s.entries, "off")
}

func TestSchedulerStopCancelsAndWaits(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	RegisterFunc("long", func(ctx context.Context) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		select {
		case canceled <- struct{}{}:
		default:
		}
		return ctx.Err()
	})

	s := NewScheduler(&SchedulerConfig{
		Enable:         true,
		ImmediatelyRun: true,
		StopTimeout:    time.Second,
		Tasks:          map[string]TaskConfig{"long": {Spec: farSpec}},
	})
	require.NoError(t, s.Start())

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("task should start")
	}

	done := make(chan struct{})
	go func() {
		s.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop should return promptly after context cancel")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("running task context should be canceled on Stop")
	}
}

func TestSchedulerStopTimeoutWarns(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	release := make(chan struct{})
	RegisterFunc("stuck", func(ctx context.Context) error {
		<-release // 不响应 ctx，模拟卡死任务
		return nil
	})

	s := NewScheduler(&SchedulerConfig{
		Enable:         true,
		ImmediatelyRun: true,
		StopTimeout:    30 * time.Millisecond,
		Tasks:          map[string]TaskConfig{"stuck": {Spec: farSpec}},
	})
	require.NoError(t, s.Start())
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	s.Stop()
	elapsed := time.Since(start)
	assert.Less(t, elapsed, 500*time.Millisecond, "Stop should not wait indefinitely")
	close(release)
}

func TestSchedulerConfigFromConf(t *testing.T) {
	conf.Reset()
	t.Cleanup(conf.Reset)

	require.NoError(t, conf.LoadFromReader(bytes.NewBufferString(`
[jupiter.cron.worker]
    enable = true
    withSeconds = true
    immediatelyRun = true
    stopTimeout = "5s"
    storeFailurePolicy = "retry"
    schemaMode = "validate"
    syncInterval = "3s"
    outputFlushInterval = "750ms"
    maxOutputSize = 256
    logRetentionDays = 5

[jupiter.cron.worker.tasks.aiPrintPoll]
    spec = "@every 10s"
    enable = true
    concurrent = true
    timeout = "2m"
    distributed = true

[jupiter.cron.worker.tasks.defaultOn]
    spec = "*/5 * * * *"
`), toml.Unmarshal))

	cfg := SchedulerConfigFromConf()
	assert.True(t, cfg.Enable)
	assert.True(t, cfg.WithSeconds)
	assert.True(t, cfg.ImmediatelyRun)
	assert.Equal(t, 5*time.Second, cfg.StopTimeout)
	assert.Equal(t, "retry", cfg.StoreFailurePolicy)
	assert.Equal(t, "validate", cfg.SchemaMode)
	assert.Equal(t, 750*time.Millisecond, cfg.OutputFlushInterval)
	assert.Equal(t, 3*time.Second, cfg.SyncInterval)
	assert.Equal(t, 256, cfg.MaxOutputSize)
	assert.Equal(t, 5, cfg.LogRetentionDays)
	assert.True(t, cfg.Tasks["aiPrintPoll"].Distributed)
	require.Contains(t, cfg.Tasks, "aiPrintPoll")
	assert.Equal(t, "@every 10s", cfg.Tasks["aiPrintPoll"].Spec)
	assert.True(t, cfg.Tasks["aiPrintPoll"].enabled())
	assert.True(t, cfg.Tasks["aiPrintPoll"].Concurrent)
	assert.Equal(t, 2*time.Minute, cfg.Tasks["aiPrintPoll"].Timeout)
	// 未写 enable 视为启用
	assert.True(t, cfg.Tasks["defaultOn"].enabled())
}

func TestSchedulerConfigFromConfDefaults(t *testing.T) {
	conf.Reset()
	t.Cleanup(conf.Reset)

	// 无配置节时返回默认值且不 panic
	cfg := SchedulerConfigFromConf()
	assert.False(t, cfg.Enable)
	assert.False(t, cfg.WithSeconds)
	assert.False(t, cfg.ImmediatelyRun)
	assert.Equal(t, defaultStopTimeout, cfg.StopTimeout)
	assert.Empty(t, cfg.Tasks)
}

func TestSchedulerConfigFromConfInvalidSpecSkipped(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	conf.Reset()
	t.Cleanup(conf.Reset)

	require.NoError(t, conf.LoadFromReader(bytes.NewBufferString(`
[jupiter.cron.worker]
    enable = true
    immediatelyRun = true

[jupiter.cron.worker.tasks.valid]
    spec = "@every 10s"

[jupiter.cron.worker.tasks.invalid]
    spec = "61 * * * *"

[jupiter.cron.worker.tasks.unregistered]
    spec = "@every 10s"
`), toml.Unmarshal))

	var calls int32
	RegisterFunc("valid", func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	})

	s := startScheduler(t, SchedulerConfigFromConf())

	waitFor(t, time.Second, func() bool { return atomic.LoadInt32(&calls) >= 1 }, "valid task should run")
	assert.Contains(t, s.entries, "valid")
	assert.NotContains(t, s.entries, "invalid")
	assert.NotContains(t, s.entries, "unregistered")
}

func TestSchedulerStartTwiceAndAfterStop(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	s := NewScheduler(&SchedulerConfig{Enable: true, StopTimeout: 50 * time.Millisecond})
	require.NoError(t, s.Start())
	assert.Error(t, s.Start())

	s.Stop()
	// 未启动过的调度器 Stop 不应 panic
	s2 := NewScheduler(&SchedulerConfig{Enable: false})
	s2.Stop()

	// 停止后不可再启动
	assert.Error(t, s.Start())
}

func TestSchedulerConcurrentStart(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	s := NewScheduler(&SchedulerConfig{Enable: true})
	t.Cleanup(s.Stop)

	firstResolving := make(chan struct{})
	release := make(chan struct{})
	var resolutions atomic.Int32
	resolveSchedulerCommand = func() (string, bool, error) {
		if resolutions.Add(1) == 1 {
			close(firstResolving)
			<-release
		}
		return "", false, nil
	}
	first := make(chan error, 1)
	go func() { first <- s.Start() }()
	<-firstResolving

	second := make(chan error, 1)
	go func() { second <- s.Start() }()
	var secondErr error
	select {
	case secondErr = <-second:
		close(release)
	case <-time.After(25 * time.Millisecond):
		close(release)
		secondErr = <-second
	}
	require.NoError(t, <-first)
	require.Error(t, secondErr)
}

func TestSchedulerStopDuringStart(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	resolving := make(chan struct{})
	release := make(chan struct{})
	resolveSchedulerCommand = func() (string, bool, error) {
		close(resolving)
		<-release
		return "", false, nil
	}
	s := NewScheduler(&SchedulerConfig{Enable: true})
	t.Cleanup(s.Stop)
	started := make(chan error, 1)
	go func() { started <- s.Start() }()
	<-resolving
	s.Stop()
	close(release)
	require.Error(t, <-started)
	assert.False(t, s.isRunning())
}

func TestSchedulerConcurrentStopWaitsForRunningTask(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	running := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	RegisterFunc("slow", func(ctx context.Context) error {
		close(running)
		<-ctx.Done()
		close(canceled)
		<-release
		return ctx.Err()
	})
	s := startScheduler(t, &SchedulerConfig{Enable: true, StopTimeout: time.Second, Tasks: map[string]TaskConfig{"slow": {Spec: farSpec}}})
	require.NoError(t, s.RunOnce("slow"))
	<-running

	first := make(chan struct{})
	go func() { s.Stop(); close(first) }()
	<-canceled
	second := make(chan struct{})
	go func() { s.Stop(); close(second) }()
	select {
	case <-second:
		close(release)
		<-first
		t.Fatal("second Stop returned while the task was running")
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	<-first
	<-second
}

func TestSchedulerConcurrentRunSafety(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	// 秒级触发 + 并发放开，配合 -race 检查 runTask/Stop 的锁安全
	var calls int32
	RegisterFunc("race", func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	})

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		s := NewScheduler(&SchedulerConfig{
			Enable:         true,
			WithSeconds:    true,
			ImmediatelyRun: true,
			StopTimeout:    200 * time.Millisecond,
			Tasks:          map[string]TaskConfig{"race": {Spec: "* * * * * *", Concurrent: true}},
		})
		require.NoError(t, s.Start())
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(30 * time.Millisecond)
			s.Stop()
		}()
	}
	wg.Wait()
	assert.Greater(t, atomic.LoadInt32(&calls), int32(0))
}

func TestSchedulerErrorReturnStillContinues(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	var calls int32
	RegisterFunc("failing", func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return errors.New("task failed")
	})

	s := startScheduler(t, &SchedulerConfig{
		Enable: true,
		Tasks:  map[string]TaskConfig{"failing": {Spec: farSpec}},
	})
	s.runTask("failing", TaskTriggerManual, nil)
	s.runTask("failing", TaskTriggerManual, nil)
	assert.Equal(t, int32(2), atomic.LoadInt32(&calls), "task should continue after returning error")
}

// ---------- RegisterResident 与代码/TOML 合并 ----------

func TestRegisterResidentRegistry(t *testing.T) {
	resetRegistry(t)

	RegisterResident(&testCommand{name: "res", fn: func(ctx context.Context) error { return nil }}, "@every 10s")
	specs := registry.residentSpecs()
	assert.Equal(t, map[string]string{"res": "@every 10s"}, specs)

	// 同名后注册覆盖
	RegisterResident(&testCommand{name: "res", fn: func(ctx context.Context) error { return nil }}, "@every 5s")
	assert.Equal(t, "@every 5s", registry.residentSpecs()["res"])

	// Register 同名覆盖为一次性，清除常驻标记
	Register(&testCommand{name: "res", fn: func(ctx context.Context) error { return nil }})
	_, ok := registry.residentSpecs()["res"]
	assert.False(t, ok)
	_, exists := registry.Get("res")
	assert.True(t, exists)

	// RegisterResident 同名覆盖一次性，恢复常驻标记
	RegisterResident(&testCommand{name: "res", fn: func(ctx context.Context) error { return nil }}, "@every 3s")
	assert.Equal(t, "@every 3s", registry.residentSpecs()["res"])

	// 空 spec 等同一次性，不记录常驻标记
	RegisterResident(&testCommand{name: "empty", fn: func(ctx context.Context) error { return nil }}, "")
	_, ok = registry.residentSpecs()["empty"]
	assert.False(t, ok)
	_, exists = registry.Get("empty")
	assert.True(t, exists)

	// RegisterFunc 仍为一次性
	RegisterFunc("fn", func(ctx context.Context) error { return nil })
	_, ok = registry.residentSpecs()["fn"]
	assert.False(t, ok)
}

func TestSchedulerResidentRegisteredAutoRuns(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	var calls int32
	RegisterResident(&testCommand{name: "res", fn: func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}}, "@every 10s")

	// 不配置任何 tasks.*，代码注册的常驻任务在 enable=true 时自动生效
	s := startScheduler(t, &SchedulerConfig{Enable: true, ImmediatelyRun: true})

	waitFor(t, time.Second, func() bool { return atomic.LoadInt32(&calls) >= 1 }, "resident task should run via immediatelyRun")
	assert.Contains(t, s.entries, "res")
	assert.Len(t, s.cron.Entries(), 1)
}

func TestSchedulerResidentRequiresGlobalEnable(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	var calls int32
	RegisterResident(&testCommand{name: "res", fn: func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}}, "@every 10s")

	s := startScheduler(t, &SchedulerConfig{Enable: false, ImmediatelyRun: true})
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, int32(0), atomic.LoadInt32(&calls))
	assert.False(t, s.started)
}

func TestSchedulerResidentTOMLOverride(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	conf.Reset()
	t.Cleanup(conf.Reset)

	require.NoError(t, conf.LoadFromReader(bytes.NewBufferString(`
[jupiter.cron.worker]
    enable = true

[jupiter.cron.worker.tasks.res]
    spec = "*/5 * * * *"
    timeout = "2m"
    concurrent = true

[jupiter.cron.worker.tasks.keepDefault]
    timeout = "1m"

[jupiter.cron.worker.tasks.off]
    enable = false

[jupiter.cron.worker.tasks.emptySpec]
    spec = ""
`), toml.Unmarshal))

	for _, name := range []string{"res", "keepDefault", "off", "emptySpec"} {
		name := name
		RegisterResident(&testCommand{name: name, fn: func(ctx context.Context) error { return nil }}, "@every 10s")
	}

	s := startScheduler(t, SchedulerConfigFromConf())

	// 字段级覆盖：spec/timeout/concurrent 取 TOML
	res := s.settings["res"]
	assert.Equal(t, "*/5 * * * *", res.Spec)
	assert.Equal(t, 2*time.Minute, res.Timeout)
	assert.True(t, res.Concurrent)

	// 未写 spec 回退代码默认
	keep := s.settings["keepDefault"]
	assert.Equal(t, "@every 10s", keep.Spec)
	assert.Equal(t, time.Minute, keep.Timeout)
	assert.False(t, keep.Concurrent)

	// enable=false 单独关闭该任务
	assert.False(t, s.settings["off"].enabled())
	assert.NotContains(t, s.entries, "off")

	// TOML spec 为空时回退代码默认 spec
	empty := s.settings["emptySpec"]
	assert.Equal(t, "@every 10s", empty.Spec)
	assert.Contains(t, s.entries, "emptySpec")
}

func TestSchedulerResidentEmptySpecSkipped(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	var calls int32
	RegisterResident(&testCommand{name: "nospec", fn: func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}}, "")

	s := startScheduler(t, &SchedulerConfig{Enable: true, ImmediatelyRun: true})
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, int32(0), atomic.LoadInt32(&calls))
	assert.NotContains(t, s.entries, "nospec")
	// 命令本身仍可用
	_, ok := registry.Get("nospec")
	assert.True(t, ok)
}

func TestSchedulerOneTimeCommandStillSchedulableByTOML(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	conf.Reset()
	t.Cleanup(conf.Reset)

	require.NoError(t, conf.LoadFromReader(bytes.NewBufferString(`
[jupiter.cron.worker]
    enable = true
    immediatelyRun = true

[jupiter.cron.worker.tasks.oneTime]
    spec = "@every 10s"
`), toml.Unmarshal))

	var calls int32
	Register(&testCommand{name: "oneTime", fn: func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}})

	s := startScheduler(t, SchedulerConfigFromConf())
	waitFor(t, time.Second, func() bool { return atomic.LoadInt32(&calls) >= 1 }, "one-time command can be scheduled via TOML")
	assert.Contains(t, s.entries, "oneTime")
}

func TestSchedulerResidentDisabledByTOMLButOneTimeFallback(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	// 常驻任务通过直接传入 SchedulerConfig.Tasks 关闭
	var calls int32
	RegisterResident(&testCommand{name: "res", fn: func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}}, "@every 10s")

	s := startScheduler(t, &SchedulerConfig{
		Enable:         true,
		ImmediatelyRun: true,
		Tasks: map[string]TaskConfig{
			"res": {Enable: boolPtr(false)},
		},
	})
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, int32(0), atomic.LoadInt32(&calls))
	assert.NotContains(t, s.entries, "res")
}

func TestSchedulerResidentImmediatelyRunUsesMergedSpec(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	// immediatelyRun 对代码注册常驻任务生效，且 TOML 覆盖后的 timeout 生效
	var calls int32
	RegisterResident(&testCommand{name: "res", fn: func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}}, "@every 10s")

	s := startScheduler(t, &SchedulerConfig{
		Enable:         true,
		ImmediatelyRun: true,
		Tasks: map[string]TaskConfig{
			"res": {Spec: "*/5 * * * *", Timeout: time.Minute},
		},
	})
	waitFor(t, time.Second, func() bool { return atomic.LoadInt32(&calls) >= 1 }, "resident task should run")
	assert.Equal(t, "*/5 * * * *", s.settings["res"].Spec)
	assert.Equal(t, time.Minute, s.settings["res"].Timeout)
}

// ---------- 任务日志存储与管理能力 ----------

func TestSchedulerLogsAndLastResult(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	dsnName := registerTestDB(t)

	var calls int32
	RegisterResident(&testCommand{name: "logtask", fn: func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}}, farSpec)

	s := startScheduler(t, &SchedulerConfig{
		Enable:      true,
		Store:       dsnName,
		TablePrefix: "m_",
		Tasks:       map[string]TaskConfig{"logtask": {Spec: farSpec}},
	})
	store := s.getStore()
	require.NotNil(t, store)
	inserting := make(chan struct{})
	release := make(chan struct{})
	require.NoError(t, store.db.Callback().Create().Before("gorm:create").Register("pause_log_insert", func(*gorm.DB) {
		close(inserting)
		<-release
	}))
	done := make(chan struct{})
	go func() {
		s.runTask("logtask", TaskTriggerCron, s.entries["logtask"])
		close(done)
	}()
	<-inserting
	beforeInsert := s.Tasks()[0].LastRun
	close(release)
	<-done
	assert.Equal(t, int32(1), atomic.LoadInt32(&calls))
	require.NotNil(t, beforeInsert)
	assert.Zero(t, beforeInsert.ID)
	assert.Equal(t, TaskStatusRunning, beforeInsert.Status)
	latest := s.Tasks()[0].LastRun
	require.NotNil(t, latest)
	assert.NotZero(t, latest.ID)
	latest.Status = TaskStatusFailed

	// 最近一次执行结果
	s.mu.Lock()
	lr := s.lastResults["logtask"]
	s.mu.Unlock()
	require.NotNil(t, lr)
	assert.Equal(t, TaskStatusSuccess, lr.Status)
	assert.Equal(t, TaskTriggerCron, lr.Trigger)
	assert.GreaterOrEqual(t, lr.DurationMs, int64(0))

	// 落库可查
	logs, total, err := s.Logs(context.Background(), LogQuery{Task: "logtask"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	require.Len(t, logs, 1)
	assert.Equal(t, TaskStatusSuccess, logs[0].Status)
	assert.Equal(t, TaskTriggerCron, logs[0].Trigger)
}

func TestSchedulerLogsFailureAndTimeoutAndSkip(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	dsnName := registerTestDB(t)

	RegisterResident(&testCommand{name: "fail", fn: func(ctx context.Context) error {
		return errors.New("boom")
	}}, "@every 10s")
	RegisterResident(&testCommand{name: "slow", fn: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}}, "@every 10s")

	release := make(chan struct{})
	RegisterResident(&testCommand{name: "block", fn: func(ctx context.Context) error {
		<-release
		return nil
	}}, "@every 10s")

	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: dsnName, Tasks: map[string]TaskConfig{
		"fail":  {Spec: "@every 10s"},
		"slow":  {Spec: "@every 10s", Timeout: 20 * time.Millisecond},
		"block": {Spec: "@every 10s"},
	}})

	s.runTask("fail", TaskTriggerCron, s.entries["fail"])
	s.runTask("slow", TaskTriggerCron, s.entries["slow"])

	// 模拟并发跳过
	done := make(chan struct{})
	go func() {
		s.runTask("block", TaskTriggerCron, s.entries["block"])
		close(done)
	}()
	waitFor(t, time.Second, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.running["block"] == 1
	}, "block task should be running")
	s.runTask("block", TaskTriggerCron, s.entries["block"])
	close(release)
	<-done

	failLogs, _, err := s.Logs(context.Background(), LogQuery{Task: "fail"})
	require.NoError(t, err)
	require.Len(t, failLogs, 1)
	assert.Equal(t, TaskStatusFailed, failLogs[0].Status)
	assert.Contains(t, failLogs[0].Error, "boom")

	slowLogs, _, err := s.Logs(context.Background(), LogQuery{Task: "slow"})
	require.NoError(t, err)
	require.Len(t, slowLogs, 1)
	assert.Equal(t, TaskStatusTimeout, slowLogs[0].Status)

	blockLogs, _, err := s.Logs(context.Background(), LogQuery{Task: "block"})
	require.NoError(t, err)
	var statuses []string
	for _, l := range blockLogs {
		statuses = append(statuses, l.Status)
	}
	assert.ElementsMatch(t, []string{TaskStatusSkipped, TaskStatusSuccess}, statuses)
}

func TestSchedulerSetEnabledPersistsAndApplies(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	dsnName := registerTestDB(t)

	var calls int32
	RegisterResident(&testCommand{name: "toggle", fn: func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}}, "@every 10s")

	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: dsnName})
	assert.Contains(t, s.entries, "toggle")

	// 关闭：立即从调度器摘除并持久化
	require.NoError(t, s.SetEnabled("toggle", false))
	assert.NotContains(t, s.entries, "toggle")

	state, err := s.getStore().loadTask(context.Background(), "toggle")
	require.NoError(t, err)
	assert.Zero(t, state.Enabled)

	// 重新开启：立即挂回
	require.NoError(t, s.SetEnabled("toggle", true))
	assert.Contains(t, s.entries, "toggle")
	state, err = s.getStore().loadTask(context.Background(), "toggle")
	require.NoError(t, err)
	assert.Equal(t, int8(1), state.Enabled)

	// 一次性命令不可切换
	Register(&testCommand{name: "oneshot", fn: func(ctx context.Context) error { return nil }})
	assert.Error(t, s.SetEnabled("oneshot", true))
	assert.Error(t, s.SetEnabled("not-exist", true))

	// 重启后保持 DB 状态：新调度器读取存储状态为关闭
	require.NoError(t, s.SetEnabled("toggle", false))
	s.Stop()

	s2 := startScheduler(t, &SchedulerConfig{Enable: true, Store: dsnName})
	assert.NotContains(t, s2.entries, "toggle")
}

func TestSchedulerConcurrentSetEnabledKeepsStoreAndCronInSync(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	RegisterResident(&testCommand{name: "toggle", fn: func(context.Context) error { return nil }}, farSpec)
	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: registerTestDB(t)})
	store := s.getStore()
	require.NotNil(t, store)

	enabledPersisted := make(chan struct{})
	disabledPersisted := make(chan struct{})
	release := make(chan struct{})
	require.NoError(t, store.db.Callback().Create().After("gorm:commit_or_rollback_transaction").Register("pause_enable", func(tx *gorm.DB) {
		state, ok := tx.Statement.Dest.(*TaskState)
		if !ok {
			return
		}
		if state.Enabled == 1 {
			close(enabledPersisted)
			<-release
		} else {
			close(disabledPersisted)
		}
	}))
	enabled := make(chan error, 1)
	go func() { enabled <- s.SetEnabled("toggle", true) }()
	<-enabledPersisted
	disabled := make(chan error, 1)
	go func() { disabled <- s.SetEnabled("toggle", false) }()
	select {
	case <-disabledPersisted:
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-enabled)
	require.NoError(t, <-disabled)

	state, err := store.loadTask(context.Background(), "toggle")
	require.NoError(t, err)
	assert.Zero(t, state.Enabled)
	assert.False(t, s.Tasks()[0].Enabled)
	assert.Empty(t, s.cron.Entries())
}

func TestSchedulerTasksList(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	RegisterResident(&testCommand{name: "codeOnly", fn: func(ctx context.Context) error { return nil }}, "@every 10s")
	RegisterResident(&testCommand{name: "codeAndToml", fn: func(ctx context.Context) error { return nil }}, "@every 10s")
	Register(&testCommand{name: "oneShot", fn: func(ctx context.Context) error { return nil }})
	Register(&testCommand{name: "tomlResident", fn: func(ctx context.Context) error { return nil }})

	s := startScheduler(t, &SchedulerConfig{Enable: true, Tasks: map[string]TaskConfig{
		"codeAndToml":  {Spec: "*/5 * * * *", Timeout: time.Minute, Concurrent: true},
		"tomlResident": {Spec: "@every 30s"},
	}})
	s.runTask("codeOnly", TaskTriggerManual, nil)

	infos := s.Tasks()
	byName := make(map[string]TaskInfo, len(infos))
	for _, info := range infos {
		byName[info.Name] = info
	}

	codeOnly := byName["codeOnly"]
	assert.Equal(t, TaskTypeResident, codeOnly.Type)
	assert.True(t, codeOnly.Enabled)
	assert.Equal(t, "@every 10s", codeOnly.Spec)
	assert.Equal(t, TaskSourceCode, codeOnly.Source)
	require.NotNil(t, codeOnly.LastRun)

	codeAndToml := byName["codeAndToml"]
	assert.Equal(t, TaskTypeResident, codeAndToml.Type)
	assert.Equal(t, "*/5 * * * *", codeAndToml.Spec)
	assert.Equal(t, TaskSourceCodeTOML, codeAndToml.Source)
	assert.True(t, codeAndToml.Concurrent)
	assert.Equal(t, "1m0s", codeAndToml.Timeout)

	tomlResident := byName["tomlResident"]
	assert.Equal(t, TaskTypeResident, tomlResident.Type)
	assert.Equal(t, "@every 30s", tomlResident.Spec)
	assert.Equal(t, TaskSourceTOML, tomlResident.Source)
	assert.True(t, tomlResident.Enabled)

	oneShot := byName["oneShot"]
	assert.Equal(t, TaskTypeOneShot, oneShot.Type)
	assert.False(t, oneShot.Enabled)
	assert.Empty(t, oneShot.Spec)
	assert.Nil(t, oneShot.LastRun)
}

func TestSchedulerRunOnceManual(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	dsnName := registerTestDB(t)

	var calls int32
	RegisterManual(&testCommand{name: "manual", fn: func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}})

	s := startScheduler(t, &SchedulerConfig{Enable: true, Store: dsnName})

	require.NoError(t, s.RunOnce("manual"))
	waitFor(t, time.Second, func() bool { return atomic.LoadInt32(&calls) == 1 }, "manual run should execute")

	waitFor(t, time.Second, func() bool {
		logs, _, _ := s.Logs(context.Background(), LogQuery{Task: "manual"})
		return len(logs) == 1 && logs[0].Status == TaskStatusSuccess
	}, "manual run log should be written")
	logs, _, err := s.Logs(context.Background(), LogQuery{Task: "manual"})
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, TaskTriggerManual, logs[0].Trigger)
	assert.Equal(t, TaskStatusSuccess, logs[0].Status)

	assert.Error(t, s.RunOnce("missing"))
}

func TestSchedulerMemoryModeWithoutStore(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	RegisterResident(&testCommand{name: "mem", fn: func(ctx context.Context) error { return nil }}, "@every 10s")

	s := startScheduler(t, &SchedulerConfig{Enable: true})
	assert.Nil(t, s.getStore())

	// 无 store 时启停仅改内存状态，列表接口能反映
	require.NoError(t, s.SetEnabled("mem", false))
	assert.NotContains(t, s.entries, "mem")
	infos := s.Tasks()
	found := false
	for _, info := range infos {
		if info.Name == "mem" {
			found = true
			assert.False(t, info.Enabled)
		}
	}
	assert.True(t, found)

	// 日志查询返回空
	logs, total, err := s.Logs(context.Background(), LogQuery{})
	require.NoError(t, err)
	assert.Equal(t, int64(0), total)
	assert.Empty(t, logs)

	// 执行仍可用，只记内存最近结果
	s.runTask("mem", TaskTriggerCron, s.entries["mem"])
	assert.Nil(t, s.Tasks()[0].LastRun)
	s.runTask("mem", TaskTriggerManual, nil)
	s.mu.Lock()
	lr := s.lastResults["mem"]
	s.mu.Unlock()
	require.NotNil(t, lr)
	assert.Equal(t, TaskStatusSuccess, lr.Status)
}

func TestSchedulerSetEnabledBeforeStart(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)

	var calls int32
	RegisterResident(&testCommand{name: "pre", fn: func(ctx context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}}, "@every 10s")

	s := NewScheduler(&SchedulerConfig{Enable: true, ImmediatelyRun: true, Store: registerTestDB(t)})
	logs, total, err := s.Logs(context.Background(), LogQuery{})
	require.NoError(t, err)
	assert.Empty(t, logs)
	assert.Zero(t, total)
	assert.False(t, s.storeTried)

	require.NoError(t, s.SetEnabled("pre", false))
	require.NoError(t, s.Start())
	t.Cleanup(s.Stop)

	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, int32(0), atomic.LoadInt32(&calls))
	assert.NotContains(t, s.entries, "pre")
}

func TestInactiveSchedulerManagementDoesNotInitializeStore(t *testing.T) {
	resetRegistry(t)
	RegisterResident(&testCommand{name: "toggle", fn: func(context.Context) error { return nil }}, farSpec)

	t.Run("globally disabled", func(t *testing.T) {
		withNoCommand(t)
		s := startScheduler(t, &SchedulerConfig{Store: "unused-store"})
		assert.Error(t, s.SetEnabled("toggle", false))
		logs, total, err := s.Logs(context.Background(), LogQuery{})
		require.NoError(t, err)
		assert.Empty(t, logs)
		assert.Zero(t, total)
		assert.False(t, s.storeTried)
	})

	t.Run("command mode", func(t *testing.T) {
		withNoCommand(t)
		resolveSchedulerCommand = func() (string, bool, error) { return "toggle", true, nil }
		s := startScheduler(t, &SchedulerConfig{Enable: true, Store: "unused-store"})
		assert.Error(t, s.SetEnabled("toggle", false))
		logs, total, err := s.Logs(context.Background(), LogQuery{})
		require.NoError(t, err)
		assert.Empty(t, logs)
		assert.Zero(t, total)
		assert.False(t, s.storeTried)
	})
}

func TestSchedulerOutputCapturedInLog(t *testing.T) {
	withNoCommand(t)
	resetRegistry(t)
	dsnName := registerTestDB(t)

	RegisterResident(&testCommand{name: "outtask", fn: func(ctx context.Context) error {
		w := Output(ctx)
		fmt.Fprintln(w, "★[2026-12-19 12:00:08] Successful")
		fmt.Fprint(w, "抖音端原生免费短剧 页：0 条数：30/30")
		fmt.Fprintf(w, "执行时间%v", 6.8)
		return nil
	}}, farSpec)

	s := startScheduler(t, &SchedulerConfig{
		Enable:      true,
		Store:       dsnName,
		TablePrefix: "m_",
		Tasks:       map[string]TaskConfig{"outtask": {Spec: farSpec}},
	})
	s.runTask("outtask", TaskTriggerCron, s.entries["outtask"])

	logs, total, err := s.Logs(context.Background(), LogQuery{Task: "outtask"})
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, logs, 1)
	// 每次写入默认补换行，已带 \n 的不重复补
	assert.Equal(t, "★[2026-12-19 12:00:08] Successful\n抖音端原生免费短剧 页：0 条数：30/30\n执行时间6.8\n", logs[0].Output)
}
