package redis

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	cfg "github.com/weijinwen/jupiter/pkg/conf"
	prome "github.com/weijinwen/jupiter/pkg/core/metric"
)

func redisCounterValue(t *testing.T, method, addr, code string) float64 {
	t.Helper()
	var m dto.Metric
	c := prome.LibHandleCounter.WithLabelValues(prome.TypeRedis, method, addr, code)
	require.NoError(t, c.Write(&m))
	return m.GetCounter().GetValue()
}

// requireRedis 在本地没有可用的 Redis 时跳过集成测试。
func requireRedis(t *testing.T) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", "localhost:6379", 200*time.Millisecond)
	if err != nil {
		t.Skipf("skip redis integration test: local redis unavailable: %v", err)
	}
	_ = conn.Close()
}

func TestInterceptor_AfterProcessCalledOnError(t *testing.T) {
	cmd := redis.NewStringCmd(context.Background(), "get", "k")
	cmdErr := errors.New("boom")
	nextErr := errors.New("next failed")

	var called bool
	hook := newInterceptor("test", DefaultConfig(), zap.NewNop()).
		setBeforeProcess(func(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
			return ctx, nil
		}).
		setAfterProcess(func(ctx context.Context, cmd redis.Cmder) error {
			called = true
			return nil
		}).
		setAfterProcessPipeline(func(ctx context.Context, cmds []redis.Cmder) error {
			called = true
			return nil
		})
	process := hook.ProcessHook(func(ctx context.Context, cmd redis.Cmder) error {
		cmd.SetErr(cmdErr)
		return nextErr
	})
	err := process(context.Background(), cmd)
	assert.ErrorIs(t, err, nextErr)
	assert.True(t, called)

	called = false
	pipeline := hook.ProcessPipelineHook(func(ctx context.Context, cmds []redis.Cmder) error {
		return nextErr
	})
	err = pipeline(context.Background(), []redis.Cmder{cmd})
	assert.ErrorIs(t, err, nextErr)
	assert.True(t, called)
}

func TestInterceptor_NoPanicWithoutBeginTime(t *testing.T) {
	config := DefaultConfig()
	config.SlowLogThreshold = time.Nanosecond
	mi := metricInterceptor("test", "addr", config, zap.NewNop())
	cmd := redis.NewStringCmd(context.Background(), "get", "k")
	assert.NotPanics(t, func() {
		_ = mi.ProcessHook(func(ctx context.Context, cmd redis.Cmder) error {
			return nil
		})(context.Background(), cmd)
	})
}

// TestInterceptorChain_FixedHookOutermost 按 go-redis 的包装顺序验证：
// 先注册的 fixedInterceptor 位于最外层，能为后续 metric/debug/access 写入起始时间。
func TestInterceptorChain_FixedHookOutermost(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)

	config := DefaultConfig()
	config.SlowLogThreshold = time.Nanosecond

	addr := "chain-addr-test"
	fixed := fixedInterceptor("comp", addr, config, logger)
	metricHook := metricInterceptor("comp", addr, config, logger)

	// 与 go-redis hooksMixin.withProcessHook 一致：从后向前包装，先注册的在外层
	hook := redis.ProcessHook(func(ctx context.Context, cmd redis.Cmder) error {
		return nil
	})
	hooks := []*interceptor{fixed, metricHook}
	for i := len(hooks) - 1; i >= 0; i-- {
		hook = hooks[i].ProcessHook(hook)
	}

	cmd := redis.NewStringCmd(context.Background(), "get", "k")
	require.NoError(t, hook(context.Background(), cmd))
	assert.Equal(t, 1, logs.FilterMessage("slow").Len())
}

func TestMetricInterceptor_CodeSemantics(t *testing.T) {
	addr := "metric-addr-test"
	name := "metric-name-test"
	config := DefaultConfig()
	mi := metricInterceptor(name, addr, config, zap.NewNop())
	ctx := context.WithValue(context.Background(), ctxBegKey, time.Now())

	// redis.Nil 只计 Empty，不计 OK/Error
	nilCmd := redis.NewStringCmd(ctx, "get", "k")
	nilCmd.SetErr(redis.Nil)
	beforeEmpty := redisCounterValue(t, "GET", addr, "Empty")
	beforeOK := redisCounterValue(t, "GET", addr, "OK")
	beforeErr := redisCounterValue(t, "GET", addr, "Error")
	require.NoError(t, mi.afterProcess(ctx, nilCmd))
	assert.Equal(t, beforeEmpty+1, redisCounterValue(t, "GET", addr, "Empty"))
	assert.Equal(t, beforeOK, redisCounterValue(t, "GET", addr, "OK"))
	assert.Equal(t, beforeErr, redisCounterValue(t, "GET", addr, "Error"))

	// 普通错误只计 Error，不计 OK
	errCmd := redis.NewStringCmd(ctx, "get", "k")
	errCmd.SetErr(errors.New("boom"))
	require.NoError(t, mi.afterProcess(ctx, errCmd))
	assert.Equal(t, beforeErr+1, redisCounterValue(t, "GET", addr, "Error"))
	assert.Equal(t, beforeOK, redisCounterValue(t, "GET", addr, "OK"))

	// 成功才计 OK
	okCmd := redis.NewStringCmd(ctx, "get", "k")
	require.NoError(t, mi.afterProcess(ctx, okCmd))
	assert.Equal(t, beforeOK+1, redisCounterValue(t, "GET", addr, "OK"))
}

func TestConfig_OnDialErrorTomlTag(t *testing.T) {
	require.NoError(t, cfg.LoadFromReader(
		strings.NewReader(`[jupiter.redis.toml-tag-test]
addr = ["127.0.0.1:6379"]
level = "panic"
`), toml.Unmarshal))
	defer cfg.Reset()

	config := RawConfig("jupiter.redis.toml-tag-test")
	assert.Equal(t, "panic", config.OnDialError)
}

func TestConfig_RawConfigMissingKeyFallback(t *testing.T) {
	config := RawConfig("jupiter.redis.missing-key-test")
	require.NotNil(t, config)
	assert.Equal(t, "error", config.OnDialError)
	assert.Equal(t, "jupiter.redis.missing-key-test", config.name)
}

func TestRenew_InvalidExpiration(t *testing.T) {
	lock := &distributedLock{
		client:  &Client{},
		key:     "k",
		value:   "v",
		options: DefaultLockOptions(),
		logger:  zap.NewNop(),
	}
	assert.Error(t, lock.Renew(context.Background(), 0))
	assert.Error(t, lock.Renew(context.Background(), -time.Second))
	assert.Error(t, lock.Renew(context.Background(), 500*time.Microsecond))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.Error(t, lock.Renew(ctx, time.Second))
}

type fakeUniversalClient struct {
	redis.UniversalClient
	mu        sync.Mutex
	evalCount int
}

func (f *fakeUniversalClient) Get(ctx context.Context, key string) *redis.StringCmd {
	cmd := redis.NewStringCmd(ctx)
	cmd.SetErr(redis.Nil)
	return cmd
}

func (f *fakeUniversalClient) SetNX(ctx context.Context, key string, value any, expiration time.Duration) *redis.BoolCmd {
	cmd := redis.NewBoolCmd(ctx)
	cmd.SetVal(true)
	return cmd
}

func (f *fakeUniversalClient) Eval(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
	if err := ctx.Err(); err != nil {
		cmd := redis.NewCmd(ctx)
		cmd.SetErr(err)
		return cmd
	}
	f.mu.Lock()
	f.evalCount++
	f.mu.Unlock()
	cmd := redis.NewCmd(ctx)
	cmd.SetVal(int64(1))
	return cmd
}

func (f *fakeUniversalClient) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.evalCount
}

// TestAutoRenew_IndependentOfLockContext 验证自动续约不会因 Lock 传入的上下文取消而失效。
func TestAutoRenew_IndependentOfLockContext(t *testing.T) {
	fake := &fakeUniversalClient{}
	client := &Client{
		UniversalClient: fake,
		config: &Config{
			name:                  "auto-renew-test",
			LockDefaultExpiration: 1500 * time.Millisecond,
			LockDefaultRetryDelay: 10 * time.Millisecond,
			LockDefaultMaxRetries: 0,
			LockDefaultTimeout:    time.Second,
		},
	}
	lock := client.NewDistributedLock("auto-renew-key").(*distributedLock)

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, lock.Lock(ctx))
	cancel() // Lock 返回后其上下文取消，续约仍应继续

	require.Eventually(t, func() bool {
		return fake.count() >= 1
	}, 2*time.Second, 20*time.Millisecond)

	require.NoError(t, lock.Unlock(context.Background()))
}
