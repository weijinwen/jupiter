package redis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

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

// requireRedis 在本地没有可用且免认证的 Redis 时跳过集成测试。
func requireRedis(t *testing.T) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", "localhost:6379", 200*time.Millisecond)
	if err != nil {
		t.Skipf("skip redis integration test: local redis unavailable: %v", err)
	}
	_ = conn.Close()

	client := redis.NewClient(&redis.Options{
		Addr:        "localhost:6379",
		DialTimeout: 200 * time.Millisecond,
		ReadTimeout: 200 * time.Millisecond,
	})
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Skipf("skip redis integration test: local redis ping failed: %v", err)
	}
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
		time.Sleep(time.Millisecond)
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
	mu           sync.Mutex
	evalCount    int
	getCount     int
	evalErrs      []error
	alwaysEvalErr error
	evalResult    any
	setErr       error
	getErr       error
	setNXResults []bool
	kv           map[string]string
	hashData     map[string]map[string]string
	scanPages    [][]string
	unlinked     []string
}

func (f *fakeUniversalClient) Get(ctx context.Context, key string) *redis.StringCmd {
	f.mu.Lock()
	f.getCount++
	gerr := f.getErr
	val, ok := "", false
	if f.kv != nil {
		val, ok = f.kv[key]
	}
	f.mu.Unlock()
	cmd := redis.NewStringCmd(ctx)
	if gerr != nil {
		cmd.SetErr(gerr)
		return cmd
	}
	if !ok {
		cmd.SetErr(redis.Nil)
		return cmd
	}
	cmd.SetVal(val)
	return cmd
}

func (f *fakeUniversalClient) Set(ctx context.Context, key string, value any, expiration time.Duration) *redis.StatusCmd {
	f.mu.Lock()
	serr := f.setErr
	if serr == nil {
		if f.kv == nil {
			f.kv = make(map[string]string)
		}
		switch v := value.(type) {
		case []byte:
			f.kv[key] = string(v)
		default:
			f.kv[key] = fmt.Sprint(v)
		}
	}
	f.mu.Unlock()
	cmd := redis.NewStatusCmd(ctx)
	if serr != nil {
		cmd.SetErr(serr)
		return cmd
	}
	cmd.SetVal("OK")
	return cmd
}

func (f *fakeUniversalClient) Scan(ctx context.Context, cursor uint64, match string, count int64) *redis.ScanCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	var next uint64
	idx := int(cursor)
	if idx < len(f.scanPages) {
		keys = append([]string(nil), f.scanPages[idx]...)
		if idx+1 < len(f.scanPages) {
			next = uint64(idx + 1)
		}
	}
	cmd := redis.NewScanCmd(ctx, nil)
	cmd.SetVal(keys, next)
	return cmd
}

func (f *fakeUniversalClient) Unlink(ctx context.Context, keys ...string) *redis.IntCmd {
	f.mu.Lock()
	f.unlinked = append(f.unlinked, keys...)
	n := int64(len(keys))
	f.mu.Unlock()
	cmd := redis.NewIntCmd(ctx)
	cmd.SetVal(n)
	return cmd
}

func (f *fakeUniversalClient) HGetAll(ctx context.Context, key string) *redis.MapStringStringCmd {
	cmd := redis.NewMapStringStringCmd(ctx)
	f.mu.Lock()
	m := f.hashData[key]
	copied := make(map[string]string, len(m))
	for k, v := range m {
		copied[k] = v
	}
	f.mu.Unlock()
	cmd.SetVal(copied)
	return cmd
}

func (f *fakeUniversalClient) SetNX(ctx context.Context, key string, value any, expiration time.Duration) *redis.BoolCmd {
	cmd := redis.NewBoolCmd(ctx)
	f.mu.Lock()
	res := true
	if len(f.setNXResults) > 0 {
		res = f.setNXResults[0]
		f.setNXResults = f.setNXResults[1:]
	}
	f.mu.Unlock()
	cmd.SetVal(res)
	return cmd
}

func (f *fakeUniversalClient) EvalSha(ctx context.Context, sha1 string, keys []string, args ...any) *redis.Cmd {
	cmd := redis.NewCmd(ctx)
	cmd.SetErr(redis.ErrNoScript)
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
	var err error
	if f.alwaysEvalErr != nil {
		err = f.alwaysEvalErr
	} else if len(f.evalErrs) > 0 {
		err = f.evalErrs[0]
		f.evalErrs = f.evalErrs[1:]
	}
	val := f.evalResult
	if val == nil {
		val = int64(1)
	}
	f.mu.Unlock()
	cmd := redis.NewCmd(ctx)
	if err != nil {
		cmd.SetErr(err)
		return cmd
	}
	cmd.SetVal(val)
	return cmd
}

func (f *fakeUniversalClient) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.evalCount
}

func (f *fakeUniversalClient) gets() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getCount
}

// startMockRESPServer 启动仅响应 PING/CLIENT 的轻量 RESP mock 服务，用于无外部 Redis 的 Build/Singleton 并发测试。
func startMockRESPServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				reader := bufio.NewReader(c)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimSpace(line)
					if strings.HasPrefix(line, "*") {
						var n int
						_, _ = fmt.Sscanf(line[1:], "%d", &n)
						args := make([]string, 0, n)
						for i := 0; i < n; i++ {
							hdr, err := reader.ReadString('\n')
							if err != nil {
								return
							}
							var size int
							_, _ = fmt.Sscanf(strings.TrimSpace(hdr)[1:], "%d", &size)
							buf := make([]byte, size+2)
							if _, err := reader.Read(buf); err != nil {
								return
							}
							args = append(args, string(buf[:size]))
						}
						cmd := ""
						if len(args) > 0 {
							cmd = strings.ToUpper(args[0])
						}
						switch cmd {
						case "PING":
							_, _ = c.Write([]byte("+PONG\r\n"))
						case "HELLO":
							_, _ = c.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
						default:
							_, _ = c.Write([]byte("+OK\r\n"))
						}
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String()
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

func TestHGetAllStruct_DecodesIntoStruct(t *testing.T) {
	type user struct {
		Name string `redis:"name"`
		Age  int    `redis:"age"`
	}
	fake := &fakeUniversalClient{
		hashData: map[string]map[string]string{
			"user:1": {"name": "Alice", "age": "28"},
		},
	}
	client := &Client{UniversalClient: fake}

	var got user
	require.NoError(t, client.HGetAllStruct(context.Background(), "user:1", &got))
	assert.Equal(t, user{Name: "Alice", Age: 28}, got)
}

func TestSetAndGetJSON(t *testing.T) {
	type payload struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	fake := &fakeUniversalClient{}
	client := &Client{UniversalClient: fake}

	require.NoError(t, client.SetJSON(context.Background(), "p:1", payload{ID: 7, Name: "jupiter"}, time.Minute))
	var got payload
	require.NoError(t, client.GetJSON(context.Background(), "p:1", &got))
	assert.Equal(t, payload{ID: 7, Name: "jupiter"}, got)
}

func TestConfig_SanitizedMasksPassword(t *testing.T) {
	c := DefaultConfig()
	c.Password = "super-secret"
	s := c.sanitized()
	assert.Equal(t, "***", s.Password)
	assert.Equal(t, "super-secret", c.Password)
}

func TestSingleton_ConcurrentAndSameNameBuildIsolated(t *testing.T) {
	addr := startMockRESPServer(t)

	// 同名多次 Build 不应互相关闭旧连接池
	cfg1 := DefaultConfig()
	cfg1.name = "same-name-build-test"
	cfg1.Addr = []string{addr}
	c1, err := cfg1.Build()
	require.NoError(t, err)
	defer func() { _ = c1.Close() }()

	c2, err := cfg1.Build()
	require.NoError(t, err)
	defer func() { _ = c2.Close() }()

	assert.NoError(t, c1.Ping(context.Background()).Err())
	assert.NoError(t, c2.Ping(context.Background()).Err())

	// 并发首次调用 Singleton 应返回同一实例
	scfg := DefaultConfig()
	scfg.name = "concurrent-singleton-test"
	scfg.Addr = []string{addr}

	const n = 8
	clients := make([]*Client, n)
	var wg sync.WaitGroup
	var errCount atomic.Int32
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cli, err := scfg.Singleton()
			if err != nil {
				errCount.Add(1)
				return
			}
			clients[idx] = cli
		}(i)
	}
	wg.Wait()
	assert.Equal(t, int32(0), errCount.Load())
	require.NotNil(t, clients[0])
	defer func() { _ = clients[0].Close() }()
	for i := 1; i < n; i++ {
		assert.Same(t, clients[0], clients[i])
	}
}

func TestInterceptor_SanitizeAndTruncateAndPipelineLabel(t *testing.T) {
	// AUTH / HELLO 脱敏
	authCmd := redis.NewStatusCmd(context.Background(), "AUTH", "myuser", "mypass")
	assert.Equal(t, []any{"AUTH", "***", "***"}, sanitizeCmdArgs(authCmd))
	assert.Equal(t, []any{"AUTH", "myuser", "mypass"}, authCmd.Args(), "original args must not be mutated")

	helloCmd := redis.NewCmd(context.Background(), "HELLO", 3, "AUTH", "alice", "s3cr3t")
	assert.Equal(t, []any{"HELLO", 3, "AUTH", "alice", "***"}, sanitizeCmdArgs(helloCmd))

	// 超长参数与返回值截断
	longVal := strings.Repeat("x", maxLogValueLen+50)
	setCmd := redis.NewStatusCmd(context.Background(), "SET", "k", longVal)
	sanitized := sanitizeCmdArgs(setCmd)
	assert.True(t, strings.HasSuffix(sanitized[2].(string), "...(truncated)"))

	strCmd := redis.NewStringCmd(context.Background(), "GET", "k")
	strCmd.SetVal(longVal)
	assert.True(t, strings.HasSuffix(response(strCmd), "...(truncated)"))

	// 中文 UTF-8 字符串截断不应拆碎多字节字符
	longCN := strings.Repeat("中", maxLogValueLen)
	cnTruncated := truncateLogString(longCN, maxLogValueLen)
	assert.True(t, utf8.ValidString(cnTruncated))
	assert.True(t, strings.HasSuffix(cnTruncated, "...(truncated)"))

	// 补充响应类型覆盖
	mapCmd := redis.NewMapStringStringCmd(context.Background(), "HGETALL", "h")
	mapCmd.SetVal(map[string]string{"a": "1"})
	assert.Contains(t, response(mapCmd), "a:1")

	sliceCmd := redis.NewSliceCmd(context.Background(), "MGET", "k1", "k2")
	sliceCmd.SetVal([]any{"v1", nil})
	assert.Contains(t, response(sliceCmd), "v1")

	// pipeline 指标使用固定 PIPELINE 标签，且访问日志包含 addr
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	addr := "pipeline-addr-test"
	mi := metricInterceptor("comp", addr, DefaultConfig(), logger)
	ai := accessInterceptor("comp", addr, DefaultConfig(), logger)
	ctx := context.WithValue(context.Background(), ctxBegKey, time.Now())

	c1 := redis.NewStringCmd(ctx, "get", "k1")
	c2 := redis.NewStatusCmd(ctx, "set", "k2", "v2")
	require.NoError(t, mi.afterProcessPipeline(ctx, []redis.Cmder{c1, c2}))

	var m dto.Metric
	h := prome.LibHandleHistogram.WithLabelValues(prome.TypeRedis, "PIPELINE", addr).(interface {
		Write(*dto.Metric) error
	})
	require.NoError(t, h.Write(&m))
	assert.GreaterOrEqual(t, m.GetHistogram().GetSampleCount(), uint64(1))

	require.NoError(t, ai.afterProcessPipeline(ctx, []redis.Cmder{c1, c2}))
	entries := logs.FilterMessage("access").All()
	require.Len(t, entries, 2)
	assert.Equal(t, addr, entries[0].ContextMap()["addr"])
}

func TestLock_OptionsZeroValuePreservesDefaultsAndDisableRetry(t *testing.T) {
	client := &Client{
		UniversalClient: &fakeUniversalClient{},
		config: &Config{
			LockDefaultExpiration: 20 * time.Second,
			LockDefaultRetryDelay: 50 * time.Millisecond,
			LockDefaultMaxRetries: -1,
			LockDefaultTimeout:    3 * time.Second,
		},
	}

	// 只传 Expiration 时，零值 MaxRetries/Timeout 不应覆盖全局默认值
	lock := client.NewDistributedLock("k", &LockOptions{Expiration: 10 * time.Second}).(*distributedLock)
	assert.Equal(t, 10*time.Second, lock.options.Expiration)
	assert.Equal(t, 50*time.Millisecond, lock.options.RetryDelay)
	assert.Equal(t, -1, lock.options.MaxRetries)
	assert.Equal(t, 3*time.Second, lock.options.Timeout)

	// 显式 DisableRetry 应把 MaxRetries 置 0
	lockNoRetry := client.NewDistributedLock("k2", &LockOptions{DisableRetry: true}).(*distributedLock)
	assert.Equal(t, 0, lockNoRetry.options.MaxRetries)
}

func TestLock_ShortExpirationAutoRenewAndDisableAutoRenew(t *testing.T) {
	fake := &fakeUniversalClient{}
	client := &Client{UniversalClient: fake}

	// 300ms 过期时间应能在过期前触发续约
	lock := client.NewDistributedLock("short-ttl", &LockOptions{
		Expiration: 300 * time.Millisecond,
	}).(*distributedLock)
	require.NoError(t, lock.Lock(context.Background()))
	assert.Equal(t, 0, fake.gets(), "new lock should not perform redundant GET before SetNX")
	require.Eventually(t, func() bool {
		return fake.count() >= 1
	}, 600*time.Millisecond, 20*time.Millisecond)
	require.NoError(t, lock.Unlock(context.Background()))

	// DisableAutoRenew 不触发后台续约
	fake2 := &fakeUniversalClient{}
	client2 := &Client{UniversalClient: fake2}
	lock2 := client2.NewDistributedLock("no-renew", &LockOptions{
		Expiration:       200 * time.Millisecond,
		DisableAutoRenew: true,
	}).(*distributedLock)
	require.NoError(t, lock2.Lock(context.Background()))
	time.Sleep(250 * time.Millisecond)
	assert.Equal(t, 0, fake2.count())
	require.NoError(t, lock2.Unlock(context.Background()))
}

func TestLock_RetryDoesNotBlockIsLocked(t *testing.T) {
	fake := &fakeUniversalClient{
		setNXResults: []bool{false, false, false, true},
	}
	client := &Client{UniversalClient: fake}
	lock := client.NewDistributedLock("busy-key", &LockOptions{
		Expiration: 5 * time.Second,
		RetryDelay: 80 * time.Millisecond,
		MaxRetries: 5,
	})

	done := make(chan error, 1)
	go func() {
		done <- lock.Lock(context.Background())
	}()

	time.Sleep(25 * time.Millisecond)
	isLockedDone := make(chan bool, 1)
	go func() {
		isLockedDone <- lock.IsLocked()
	}()
	select {
	case <-isLockedDone:
	case <-time.After(60 * time.Millisecond):
		t.Fatal("IsLocked blocked while Lock was waiting for retry delay")
	}

	require.NoError(t, <-done)
	require.NoError(t, lock.Unlock(context.Background()))
}

func TestLock_AutoRenewRetriesTransientErrorAndStopsOnNotHeld(t *testing.T) {
	// 临时错误后应继续重试直到成功
	fake := &fakeUniversalClient{
		evalErrs: []error{errors.New("temporary network error")},
	}
	client := &Client{UniversalClient: fake}
	lock := client.NewDistributedLock("transient-renew", &LockOptions{
		Expiration: 300 * time.Millisecond,
	}).(*distributedLock)
	require.NoError(t, lock.Lock(context.Background()))
	require.Eventually(t, func() bool {
		return fake.count() >= 2
	}, 1*time.Second, 20*time.Millisecond)
	require.NoError(t, lock.Unlock(context.Background()))

	// 返回 0（ErrLockNotHeld）后应停止自动续约并清理 locked 标记
	fake2 := &fakeUniversalClient{
		evalResult: int64(0),
	}
	client2 := &Client{UniversalClient: fake2}
	lock2 := client2.NewDistributedLock("lost-renew", &LockOptions{
		Expiration: 210 * time.Millisecond,
	}).(*distributedLock)
	require.NoError(t, lock2.Lock(context.Background()))
	require.Eventually(t, func() bool {
		return fake2.count() >= 1
	}, 500*time.Millisecond, 15*time.Millisecond)
	time.Sleep(250 * time.Millisecond)
	assert.Equal(t, 1, fake2.count(), "auto renew should stop after ErrLockNotHeld")
	lock2.mu.Lock()
	assert.False(t, lock2.locked)
	lock2.mu.Unlock()
	err := lock2.Unlock(context.Background())
	assert.ErrorIs(t, err, ErrLockNotHeld)
}
