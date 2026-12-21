// Copyright 2021 rex lv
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

package application

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	//go-lint
	_ "github.com/weijinwen/jupiter/pkg/core/autoproc"

	"github.com/fatih/color"
	"github.com/weijinwen/jupiter/pkg/conf"
	_ "github.com/weijinwen/jupiter/pkg/conf/datasource/file"
	_ "github.com/weijinwen/jupiter/pkg/conf/datasource/http"
	"github.com/weijinwen/jupiter/pkg/core/ecode"
	"github.com/weijinwen/jupiter/pkg/core/hooks"
	"github.com/weijinwen/jupiter/pkg/core/signals"
	"github.com/weijinwen/jupiter/pkg/flag"
	"github.com/weijinwen/jupiter/pkg/server"
	"github.com/weijinwen/jupiter/pkg/util/xcycle"
	"github.com/weijinwen/jupiter/pkg/util/xdebug"
	"github.com/weijinwen/jupiter/pkg/util/xgo"
	"github.com/weijinwen/jupiter/pkg/worker"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

// defaultGracefulStopTimeout 信号或 server 异常触发优雅停机时的默认超时
const defaultGracefulStopTimeout = 3 * time.Second

// ErrStopped 应用正在停止或已经停止，无法注册或启动服务器。
var ErrStopped = errors.New("jupiter: application already stopped")

// Application is the framework's instance, it contains the servers, workers, client and configuration settings.
// 推荐通过 New/DefaultApp 创建；零值 &Application{} 也可直接使用（字段惰性初始化），
// 如需设置 HideBanner 或 WithDisable，应在 Startup 之前完成。
type Application struct {
	cycle      *xcycle.Cycle
	smu        *sync.RWMutex
	fieldsOnce sync.Once
	initOnce   sync.Once
	stopOnce   sync.Once
	servers    []server.Server
	logger     *xlog.Logger
	disableMap map[Disable]bool
	HideBanner bool
	// GracefulStopTimeout 信号（SIGINT/SIGTERM）或 server 异常触发优雅停机时传给各 server 的超时，
	// 零值或负数使用默认 3s。须在 Run 之前设置。
	GracefulStopTimeout time.Duration
	// initErr 初始化（参数解析）错误，由 Startup 返回
	initErr error
	// stopping 记录停机流程是否已经开始，由 smu 保护。
	stopping bool
	// stopped 在完整停机流程（含 AfterStop hook）结束后关闭
	stopped chan struct{}
	// stopErr 停机过程中 server 返回的错误汇总，仅在 stopped 关闭后读取
	stopErr error
}

// New create a new Application instance
func New(fns ...func() error) (*Application, error) {
	app := &Application{}
	if err := app.Startup(fns...); err != nil {
		return nil, err
	}
	return app, nil
}

func DefaultApp() *Application {
	app := &Application{}
	app.initialize()
	return app
}

// run hooks
func (app *Application) runHooks(stage hooks.Stage) {
	hooks.Do(stage)
}

// RegisterHooks register a stage Hook
func (app *Application) RegisterHooks(stage hooks.Stage, fns ...func()) {
	hooks.Register(stage, fns...)
}

func (app *Application) RegisterWorker(name string, fn func(ctx context.Context) error) {
	worker.RegisterFunc(name, fn)
}

// ensureFields 惰性初始化内部字段，保证零值 Application 调用任意入口不会 nil panic
func (app *Application) ensureFields() {
	app.fieldsOnce.Do(func() {
		app.cycle = xcycle.NewCycle()
		app.smu = &sync.RWMutex{}
		if app.servers == nil {
			app.servers = make([]server.Server, 0)
		}
		app.logger = xlog.Jupiter()
		if app.disableMap == nil {
			app.disableMap = make(map[Disable]bool)
		}
		app.stopped = make(chan struct{})
	})
}

// initialize application
func (app *Application) initialize() {
	app.ensureFields()
	app.initOnce.Do(func() {
		app.initErr = app.parseFlags()
		_ = app.printBanner()
	})
}

// Startup ..
func (app *Application) Startup(fns ...func() error) error {
	app.initialize()
	if app.initErr != nil {
		return app.initErr
	}
	return xgo.SerialUntilError(fns...)()
}

// Defer ..
// Deprecated: use AfterStop instead
// func (app *Application) Defer(fns ...func() error) {
// 	app.AfterStop(fns...)
// }

// BeforeStop hook
// Deprecated: use RegisterHooks instead
// func (app *Application) BeforeStop(fns ...func() error) {
// 	app.RegisterHooks(StageBeforeStop, fns...)
// }

// AfterStop hook
// Deprecated: use RegisterHooks instead
// func (app *Application) AfterStop(fns ...func() error) {
// 	app.RegisterHooks(StageAfterStop, fns...)
// }

// Serve registers servers for Run. It returns ErrStopped once shutdown begins.
func (app *Application) Serve(s ...server.Server) error {
	app.ensureFields()
	app.smu.Lock()
	defer app.smu.Unlock()
	if app.stopping {
		return ErrStopped
	}
	app.servers = append(app.servers, s...)
	return nil
}

// SetGovernor set governor addr (default 127.0.0.1:0)
// Deprecated
//func (app *Application) SetGovernor(addr string) {
//	app.governorAddr = addr
//}

// Run run application
func (app *Application) Run(servers ...server.Server) error {
	if err := app.Serve(servers...); err != nil {
		return err
	}

	hooks.Do(hooks.Stage_BeforeRun)
	defer app.clean()
	if scheduler := worker.DefaultScheduler(); scheduler != nil {
		defer scheduler.Stop()
	}

	app.waitSignals() //start signal listen task in goroutine

	// 停机可能在 BeforeRun 执行期间开始，此时等待停机结果。
	if err := app.startServers(); err != nil {
		<-app.stopped
		return app.stopErr
	}

	//blocking and wait quit
	err := <-app.cycle.Wait()
	if err != nil {
		// server 运行期或停机期返回错误：触发（或等待进行中的）完整优雅停机，
		// 保证其余 server 被停止、BeforeStop/AfterStop hook 执行完毕后再返回
		ctx, cancel := context.WithTimeout(context.Background(), app.gracefulStopTimeout())
		_ = app.GracefulStop(ctx)
		cancel()
	}
	<-app.stopped
	if err == nil {
		err = app.stopErr
	}
	if err != nil {
		app.logger.Error("jupiter shutdown with error", xlog.FieldMod(ecode.ModApp), xlog.FieldErr(err))
		return err
	}
	app.logger.Info("shutdown jupiter, bye!", xlog.FieldMod(ecode.ModApp))
	return nil
}

// clean after app quit
func (app *Application) clean() {
	_ = xlog.Default().Sync()
	_ = xlog.Jupiter().Sync()
}

// Stop application immediately after necessary cleanup.
// 返回各 server Stop 的错误汇总；重复调用返回首次停机的结果。
func (app *Application) Stop() error {
	app.ensureFields()
	app.stopOnce.Do(func() {
		app.shutdown("stop", func(s server.Server) error { return s.Stop() })
	})
	return app.stopErr
}

// GracefulStop application after necessary cleanup.
// 返回各 server GracefulStop 的错误汇总；重复调用返回首次停机的结果。
func (app *Application) GracefulStop(ctx context.Context) error {
	app.ensureFields()
	app.stopOnce.Do(func() {
		app.shutdown("graceful stop", func(s server.Server) error { return s.GracefulStop(ctx) })
	})
	return app.stopErr
}

// shutdown 执行完整停机流程：BeforeStop → 并行停止 worker 与 server → 等待 Serve 退出 → AfterStop。
// 停止错误只汇总到 stopErr，不写入 cycle，避免 Run 在 AfterStop 完成前提前返回。
func (app *Application) shutdown(event string, stop func(server.Server) error) {
	app.smu.Lock()
	app.stopping = true
	servers := app.servers
	app.smu.Unlock()

	defer close(app.stopped)
	app.runHooks(hooks.Stage_BeforeStop)

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	if scheduler := worker.DefaultScheduler(); scheduler != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			scheduler.Stop()
		}()
	}
	for _, s := range servers {
		wg.Add(1)
		go func(s server.Server) {
			defer wg.Done()
			info := s.Info()
			app.logger.Info("exit server", xlog.FieldMod(ecode.ModApp), xlog.FieldEvent(event), xlog.FieldName(info.Name), xlog.FieldAddr(info.Address))
			if err := stop(s); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s server %s: %w", event, info.Name, err))
				mu.Unlock()
			}
		}(s)
	}
	wg.Wait()
	// 等待 startServers 中各 Serve 退出
	<-app.cycle.Done()
	app.runHooks(hooks.Stage_AfterStop)
	app.stopErr = errors.Join(errs...)
	app.cycle.Close()
}

// gracefulStopTimeout 返回优雅停机超时，未设置时回落默认 3s
func (app *Application) gracefulStopTimeout() time.Duration {
	if app.GracefulStopTimeout > 0 {
		return app.GracefulStopTimeout
	}
	return defaultGracefulStopTimeout
}

// waitSignals wait signal
func (app *Application) waitSignals() {
	app.logger.Info("init listen signal", xlog.FieldMod(ecode.ModApp), xlog.FieldEvent("init"))
	signals.Shutdown(func(grace bool) { //when get shutdown signal
		if grace {
			ctx, cancel := context.WithTimeout(context.Background(), app.gracefulStopTimeout())
			defer cancel()
			_ = app.GracefulStop(ctx)
		} else {
			_ = app.Stop()
		}
	})
}

// startServers 将每个 server 的 Serve 独立提交到 cycle：
// 任一 server 出错会立即上报给 Run（不再像 errgroup 那样等待所有 server 退出），
// 停机时 cycle.Done() 仍会等待所有 Serve 返回。
func (app *Application) startServers() error {
	// 持锁提交全部 Serve，确保停机等待 cycle.Done 前不再增加任务。
	app.smu.RLock()
	defer app.smu.RUnlock()
	if app.stopping {
		return ErrStopped
	}
	for _, s := range app.servers {
		app.cycle.Run(func() (err error) {
			info := s.Info()
			app.logger.Info("start server", xlog.FieldMod(ecode.ModApp), xlog.FieldEvent("init"), xlog.FieldName(info.Name), xlog.FieldAddr(info.Address), xlog.Any("scheme", info.Scheme))
			if err = s.Serve(); err != nil {
				app.logger.Error("server exited with error", xlog.FieldMod(ecode.ModApp), xlog.FieldName(info.Name), xlog.FieldAddr(info.Address), xlog.FieldErr(err))
			}
			return
		})
	}
	return nil
}

// parseFlags init
func (app *Application) parseFlags() error {
	if app.isDisable(DisableParserFlag) {
		app.logger.Info("parseFlags disable", xlog.FieldMod(ecode.ModApp))
		return nil
	}

	if err := flag.Parse(); err != nil {
		return err
	}
	// 未传 --config 时也触发 OnLoaded，保证依赖默认值的组件完成初始化
	conf.EnsureLoaded()
	return nil
}

func (app *Application) isDisable(d Disable) bool {
	b, ok := app.disableMap[d]
	if !ok {
		return false
	}
	return b
}

// printBanner init
func (app *Application) printBanner() error {
	if app.HideBanner {
		return nil
	}

	if xdebug.IsTestingMode() {
		return nil
	}

	const banner = `
   (_)_   _ _ __ (_) |_ ___ _ __
   | | | | | '_ \| | __/ _ \ '__|
   | | |_| | |_) | | ||  __/ |
  _/ |\__,_| .__/|_|\__\___|_|
 |__/      |_|

 Welcome to jupiter, starting application ...
`
	fmt.Println(color.GreenString(banner))
	return nil
}
