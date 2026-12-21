package application

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/weijinwen/jupiter/pkg/core/hooks"
)

// armedAfterStop 注册一个仅在当前测试生效的 AfterStop hook（hooks 为全局注册，测试结束后解除）
func armedAfterStop(t *testing.T, fn func()) {
	t.Helper()
	var armed atomic.Bool
	armed.Store(true)
	hooks.Register(hooks.Stage_AfterStop, func() {
		if armed.Load() {
			fn()
		}
	})
	t.Cleanup(func() { armed.Store(false) })
}

// blockingServer 返回一个 Serve 阻塞到被停止的模拟 server
func blockingServer(name string, stopErr error) (*MockServer, chan struct{}) {
	serving := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv := &MockServer{name: name, scheme: "http"}
	srv.On("Serve").Run(func(mock.Arguments) {
		close(serving)
		<-release
	}).Return(nil).Once()
	unblock := func(mock.Arguments) { once.Do(func() { close(release) }) }
	srv.On("GracefulStop", mock.Anything).Run(unblock).Return(stopErr).Maybe()
	srv.On("Stop").Run(unblock).Return(stopErr).Maybe()
	return srv, serving
}

func waitRun(t *testing.T, errCh <-chan error) error {
	t.Helper()
	select {
	case err := <-errCh:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func TestRunStopsOtherServersAndRunsHooksOnServerError(t *testing.T) {
	app := DefaultApp()
	var afterStop atomic.Bool
	armedAfterStop(t, func() { afterStop.Store(true) })

	healthy, _ := blockingServer("healthy", nil)
	broken := &MockServer{name: "broken", scheme: "http"}
	broken.On("Serve").Return(assert.AnError).Once()
	broken.On("GracefulStop", mock.Anything).Return(nil).Maybe()

	errCh := make(chan error, 1)
	go func() { errCh <- app.Run(healthy, broken) }()

	err := waitRun(t, errCh)
	require.ErrorIs(t, err, assert.AnError)
	healthy.AssertCalled(t, "GracefulStop", mock.Anything)
	assert.True(t, afterStop.Load(), "AfterStop hook 应在 Run 返回前执行")
}

func TestRunWaitsAfterStopHooksWhenStopFails(t *testing.T) {
	app := DefaultApp()
	var afterStop atomic.Bool
	armedAfterStop(t, func() {
		time.Sleep(50 * time.Millisecond)
		afterStop.Store(true)
	})

	srv, serving := blockingServer("http", assert.AnError)
	errCh := make(chan error, 1)
	go func() { errCh <- app.Run(srv) }()
	<-serving

	stopErr := app.GracefulStop(context.Background())
	require.ErrorIs(t, stopErr, assert.AnError)

	err := waitRun(t, errCh)
	require.ErrorIs(t, err, assert.AnError)
	assert.True(t, afterStop.Load(), "Run 不应在 AfterStop 完成前返回")
}

func TestRunReturnsNilAfterCleanGracefulStop(t *testing.T) {
	app := DefaultApp()
	srv, serving := blockingServer("http", nil)
	errCh := make(chan error, 1)
	go func() { errCh <- app.Run(srv) }()
	<-serving

	require.NoError(t, app.GracefulStop(context.Background()))
	require.NoError(t, waitRun(t, errCh))
}

func TestStopReturnsAggregatedErrors(t *testing.T) {
	app := DefaultApp()
	failing := &MockServer{name: "failing", scheme: "http"}
	failing.On("Stop").Return(assert.AnError).Once()
	ok := &MockServer{name: "ok", scheme: "http"}
	ok.On("Stop").Return(nil).Once()
	require.NoError(t, app.Serve(failing, ok))

	err := app.Stop()
	require.ErrorIs(t, err, assert.AnError)
	assert.Contains(t, err.Error(), "failing")
	// 重复调用返回首次结果，且不会再次停止 server
	require.ErrorIs(t, app.Stop(), assert.AnError)
	require.ErrorIs(t, app.GracefulStop(context.Background()), assert.AnError)
	failing.AssertNumberOfCalls(t, "Stop", 1)
}

func TestZeroValueApplication(t *testing.T) {
	t.Run("serve and stop", func(t *testing.T) {
		app := &Application{}
		srv := &MockServer{name: "http", scheme: "http"}
		srv.On("Stop").Return(nil).Once()
		require.NotPanics(t, func() {
			require.NoError(t, app.Serve(srv))
			require.NoError(t, app.Stop())
		})
		assert.True(t, srv.stopped)
	})
	t.Run("graceful stop without serve", func(t *testing.T) {
		app := &Application{}
		require.NotPanics(t, func() {
			require.NoError(t, app.GracefulStop(context.Background()))
		})
	})
	t.Run("with disable before startup", func(t *testing.T) {
		app := &Application{HideBanner: true}
		require.NotPanics(t, func() {
			app.WithOptions(WithDisable(DisableParserFlag))
		})
		require.NoError(t, app.Startup())
		// initialize 不得覆盖 Startup 前设置的禁用项
		assert.True(t, app.isDisable(DisableParserFlag))
	})
}

func TestConcurrentServeAndStop(t *testing.T) {
	app := DefaultApp()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv := &MockServer{name: "s", scheme: "http"}
			srv.On("Stop").Return(nil).Once()
			if err := app.Serve(srv); err != nil {
				assert.ErrorIs(t, err, ErrStopped)
				return
			}
			<-app.stopped
			srv.AssertExpectations(t)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = app.Stop()
	}()
	wg.Wait()
}

func TestRunAfterStopReturnsErrStopped(t *testing.T) {
	app := DefaultApp()
	require.NoError(t, app.Stop())

	srv := &MockServer{name: "late", scheme: "http"}
	require.ErrorIs(t, app.Serve(srv), ErrStopped)
	require.ErrorIs(t, app.Run(srv), ErrStopped)
	srv.AssertNotCalled(t, "Serve")
}

func TestRunDoesNotStartServersWhenStoppedInBeforeRun(t *testing.T) {
	app := DefaultApp()
	srv := &MockServer{name: "http", scheme: "http"}
	srv.On("Stop").Return(assert.AnError).Once()
	var armed atomic.Bool
	armed.Store(true)
	hooks.Register(hooks.Stage_BeforeRun, func() {
		if armed.CompareAndSwap(true, false) {
			_ = app.Stop()
		}
	})
	t.Cleanup(func() { armed.Store(false) })

	errCh := make(chan error, 1)
	go func() { errCh <- app.Run(srv) }()
	require.ErrorIs(t, waitRun(t, errCh), assert.AnError)
	require.ErrorIs(t, app.startServers(), ErrStopped)
	srv.AssertNotCalled(t, "Serve")
}

func TestGracefulStopTimeout(t *testing.T) {
	app := &Application{}
	assert.Equal(t, defaultGracefulStopTimeout, app.gracefulStopTimeout())
	app.GracefulStopTimeout = -time.Second
	assert.Equal(t, defaultGracefulStopTimeout, app.gracefulStopTimeout())
	app.GracefulStopTimeout = 10 * time.Second
	assert.Equal(t, 10*time.Second, app.gracefulStopTimeout())
}

func TestRunServerErrorUsesConfiguredStopTimeout(t *testing.T) {
	app := DefaultApp()
	app.GracefulStopTimeout = 7 * time.Second

	deadlineCh := make(chan time.Duration, 1)
	healthy := &MockServer{name: "healthy", scheme: "http"}
	release := make(chan struct{})
	healthy.On("Serve").Run(func(mock.Arguments) { <-release }).Return(nil).Once()
	healthy.On("GracefulStop", mock.Anything).Run(func(args mock.Arguments) {
		deadline, _ := args.Get(0).(context.Context).Deadline()
		deadlineCh <- time.Until(deadline)
		close(release)
	}).Return(nil).Once()
	broken := &MockServer{name: "broken", scheme: "http"}
	broken.On("Serve").Return(assert.AnError).Once()
	broken.On("GracefulStop", mock.Anything).Return(nil).Maybe()

	errCh := make(chan error, 1)
	go func() { errCh <- app.Run(healthy, broken) }()
	require.ErrorIs(t, waitRun(t, errCh), assert.AnError)

	remaining := <-deadlineCh
	assert.Greater(t, remaining, 5*time.Second)
	assert.LessOrEqual(t, remaining, 7*time.Second)
}

func TestStartupReturnsInitError(t *testing.T) {
	app := &Application{}
	app.ensureFields()
	app.initOnce.Do(func() { app.initErr = assert.AnError })

	called := false
	err := app.Startup(func() error {
		called = true
		return nil
	})
	require.ErrorIs(t, err, assert.AnError)
	assert.False(t, called, "初始化失败时不应继续执行 fns")
}

func TestResolveHostname(t *testing.T) {
	ok := func() (string, error) { return "node-1", nil }
	fail := func() (string, error) { return "", assert.AnError }
	empty := func() (string, error) { return "", nil }

	assert.Equal(t, "node-1", resolveHostname(ok))

	t.Setenv("HOSTNAME", "pod-abc")
	assert.Equal(t, "pod-abc", resolveHostname(fail))
	assert.Equal(t, "pod-abc", resolveHostname(empty))

	t.Setenv("HOSTNAME", "")
	assert.Equal(t, "unknown", resolveHostname(fail))
}
