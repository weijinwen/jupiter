package redis

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/weijinwen/jupiter/pkg/core/ecode"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

// ErrLockNotHeld 表示尝试释放或续约当前实例不持有（或已过期）的锁。
var ErrLockNotHeld = errors.New("尝试释放或续约不持有的锁或锁已过期")

var (
	unlockScript = redis.NewScript(`
		if redis.call("GET", KEYS[1]) == ARGV[1] then
			return redis.call("DEL", KEYS[1])
		else
			return 0
		end
	`)
	renewScript = redis.NewScript(`
		if redis.call("GET", KEYS[1]) == ARGV[1] then
			return redis.call("PEXPIRE", KEYS[1], ARGV[2])
		else
			return 0
		end
	`)
	ttlScript = redis.NewScript(`
		if redis.call("GET", KEYS[1]) == ARGV[1] then
			return redis.call("PTTL", KEYS[1])
		else
			return -2
		end
	`)
)

// DistributedLock 分布式锁接口
type DistributedLock interface {
	// Lock 获取锁，阻塞直到获取成功或上下文取消
	Lock(ctx context.Context) error
	// TryLock 尝试获取锁，非阻塞
	TryLock(ctx context.Context) (bool, error)
	// Unlock 释放锁
	Unlock(ctx context.Context) error
	// Renew 续约锁，延长锁的过期时间
	Renew(ctx context.Context, expiration time.Duration) error
	// TTL 查询当前实例持有锁的剩余租期；未持有或已过期返回 ErrLockNotHeld
	TTL(ctx context.Context) (time.Duration, error)
	// IsLocked 检查锁是否被当前实例持有
	IsLocked() bool
}

// LockOptions 锁选项配置
type LockOptions struct {
	// Expiration 锁的过期时间，默认为30秒
	Expiration time.Duration
	// RetryDelay 获取锁失败后的重试间隔，默认为100毫秒
	RetryDelay time.Duration
	// MaxRetries 最大重试次数，-1表示无限重试，默认为-1
	MaxRetries int
	// Timeout 获取锁的总超时时间，0表示不超时，默认为0
	Timeout time.Duration
	// DisableRetry 显式禁用重试，避免与零值 MaxRetries==0 混淆
	DisableRetry bool
	// DisableAutoRenew 显式关闭后台自动续约
	DisableAutoRenew bool
	// OnLockLost 当后台自动续约确认锁已丢失或过期时触发（单次持锁周期最多触发一次）
	OnLockLost func()
}

// DefaultLockOptions 返回默认的锁选项
func (rc *Client) DefaultLockOptions() *LockOptions {
	// 尝试从配置中获取默认值
	var expiration time.Duration = 30 * time.Second
	var retryDelay time.Duration = 100 * time.Millisecond
	var maxRetries int = -1
	var timeout time.Duration = 0

	// 尝试获取配置
	if config, err := rc.getConfig(); err == nil {
		if config.LockDefaultExpiration > 0 {
			expiration = config.LockDefaultExpiration
		}
		if config.LockDefaultRetryDelay > 0 {
			retryDelay = config.LockDefaultRetryDelay
		}
		if config.LockDefaultMaxRetries != 0 {
			maxRetries = config.LockDefaultMaxRetries
		}
		if config.LockDefaultTimeout >= 0 {
			timeout = config.LockDefaultTimeout
		}
	}

	return &LockOptions{
		Expiration: expiration,
		RetryDelay: retryDelay,
		MaxRetries: maxRetries,
		Timeout:    timeout,
	}
}

// DefaultLockOptions 返回默认的锁选项（全局函数）
func DefaultLockOptions() *LockOptions {
	return &LockOptions{
		Expiration: 30 * time.Second,
		RetryDelay: 100 * time.Millisecond,
		MaxRetries: -1, // 无限重试
		Timeout:    0,  // 不超时
	}
}

// distributedLock 分布式锁实现
type distributedLock struct {
	client      *Client
	key         string
	value       string
	options     *LockOptions
	mu          sync.Mutex
	locked      bool
	logger      *zap.Logger
	renewTimer  *time.Timer
	renewCancel context.CancelFunc
}

// NewDistributedLock 创建一个新的分布式锁实例
func (rc *Client) NewDistributedLock(key string, opts ...*LockOptions) DistributedLock {
	options := rc.DefaultLockOptions()
	if len(opts) > 0 && opts[0] != nil {
		if opts[0].Expiration > 0 {
			options.Expiration = opts[0].Expiration
		}
		if opts[0].RetryDelay > 0 {
			options.RetryDelay = opts[0].RetryDelay
		}
		if opts[0].DisableRetry {
			options.MaxRetries = 0
		} else if opts[0].MaxRetries != 0 {
			options.MaxRetries = opts[0].MaxRetries
		}
		if opts[0].Timeout > 0 {
			options.Timeout = opts[0].Timeout
		}
		options.DisableAutoRenew = opts[0].DisableAutoRenew
		options.OnLockLost = opts[0].OnLockLost
	}

	// 生成唯一的锁值，用于标识锁的持有者
	value, err := generateUniqueValue()
	if err != nil {
		xlog.Jupiter().Error("生成锁唯一值失败", xlog.FieldErr(err))
		// 如果生成唯一值失败，使用时间戳作为后备方案
		value = fmt.Sprintf("%d", time.Now().UnixNano())
	}

	return &distributedLock{
		client:  rc,
		key:     key,
		value:   value,
		options: options,
		logger:  xlog.Jupiter().Named(ecode.ModClientRedis).With(zap.String("lock_key", key)),
	}
}

// Lock 获取锁，阻塞直到获取成功或上下文取消
func (dl *distributedLock) Lock(ctx context.Context) error {
	// 仅在本地标记持有时才发 GET 复核，避免新锁多发一次请求；且等待重试期间不持有 dl.mu。
	dl.mu.Lock()
	alreadyHeld := dl.locked
	dl.mu.Unlock()
	if alreadyHeld {
		if dl.isLockedInternal() {
			return nil
		}
		dl.mu.Lock()
		dl.locked = false
		dl.mu.Unlock()
	}

	// 设置超时上下文
	var cancel context.CancelFunc
	if dl.options.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, dl.options.Timeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	retryCount := 0
	for {
		if err := ctx.Err(); err != nil {
			dl.logger.Error("获取锁超时或取消",
				zap.Int("retry_count", retryCount),
				zap.Error(err))
			return fmt.Errorf("获取锁超时或取消: %w", err)
		}

		// 仅在发起单次 SET NX 及更新本地状态时持有 dl.mu
		dl.mu.Lock()
		success, err := dl.tryLockLocked(ctx)
		dl.mu.Unlock()
		if err != nil {
			dl.logger.Error("尝试获取锁失败", zap.Error(err))
			return fmt.Errorf("尝试获取锁失败: %w", err)
		}

		if success {
			dl.logger.Info("成功获取分布式锁")
			return nil
		}

		// 检查重试次数
		if dl.options.MaxRetries >= 0 && retryCount >= dl.options.MaxRetries {
			dl.logger.Error("达到最大重试次数", zap.Int("max_retries", dl.options.MaxRetries))
			return errors.New("达到最大重试次数")
		}

		// 等待重试间隔期间不持有 dl.mu，使用 NewTimer 避免循环分配泄漏
		timer := time.NewTimer(dl.options.RetryDelay)
		select {
		case <-timer.C:
			retryCount++
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			dl.logger.Error("获取锁超时或取消",
				zap.Int("retry_count", retryCount),
				zap.Error(ctx.Err()))
			return fmt.Errorf("获取锁超时或取消: %w", ctx.Err())
		}
	}
}

// TryLock 尝试获取锁，非阻塞
func (dl *distributedLock) TryLock(ctx context.Context) (bool, error) {
	dl.mu.Lock()
	defer dl.mu.Unlock()

	// 仅在本地标记持有时才发 GET 复核
	if dl.locked {
		if dl.isLockedInternal() {
			return true, nil
		}
		dl.locked = false
	}

	return dl.tryLockLocked(ctx)
}

// tryLockLocked 内部实现，实际执行获取锁操作，调用方需持有 dl.mu。
func (dl *distributedLock) tryLockLocked(ctx context.Context) (bool, error) {
	// 使用SET命令的NX和EX选项实现原子性获取锁
	result, err := dl.client.SetNX(ctx, dl.key, dl.value, dl.options.Expiration).Result()
	if err != nil {
		return false, fmt.Errorf("执行SET NX命令失败: %w", err)
	}

	if result {
		dl.locked = true
		// 成功获取锁，启动自动续约（使用独立生命周期，不绑定本次获取锁的上下文）
		dl.startAutoRenewLocked()
	}

	return result, nil
}

// evalInt64 将 Lua 脚本结果安全转换为 int64，避免类型断言 panic。
func evalInt64(result any) (int64, error) {
	v, ok := result.(int64)
	if !ok {
		return 0, fmt.Errorf("unexpected redis eval result type: %T", result)
	}
	return v, nil
}

// Unlock 释放锁
func (dl *distributedLock) Unlock(ctx context.Context) error {
	dl.mu.Lock()
	defer dl.mu.Unlock()

	// 停止自动续约并清理本地持有标记
	dl.stopAutoRenewLocked()
	dl.locked = false

	result, err := unlockScript.Run(ctx, dl.client, []string{dl.key}, dl.value).Result()
	if err != nil {
		dl.logger.Error("释放锁失败", zap.Error(err))
		return fmt.Errorf("释放锁失败: %w", err)
	}

	// 检查结果
	deleted, err := evalInt64(result)
	if err != nil {
		return err
	}
	if deleted == 0 {
		dl.logger.Warn("尝试释放不持有的锁或锁已过期")
		return ErrLockNotHeld
	}

	dl.logger.Info("成功释放分布式锁")
	return nil
}

// Renew 续约锁，延长锁的过期时间
func (dl *distributedLock) Renew(ctx context.Context, expiration time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expiration <= 0 {
		return errors.New("续约时间必须大于 0")
	}
	expireMillis := expiration.Milliseconds()
	if expireMillis <= 0 {
		return errors.New("续约时间必须至少为 1 毫秒")
	}

	dl.mu.Lock()
	defer dl.mu.Unlock()

	result, err := renewScript.Run(ctx, dl.client, []string{dl.key}, dl.value, expireMillis).Result()
	if err != nil {
		dl.logger.Error("续约锁失败", zap.Error(err))
		return fmt.Errorf("续约锁失败: %w", err)
	}

	// 检查结果
	renewed, err := evalInt64(result)
	if err != nil {
		return err
	}
	if renewed == 0 {
		dl.locked = false
		dl.logger.Warn("尝试续约不持有的锁或锁已过期")
		return ErrLockNotHeld
	}

	dl.logger.Info("成功续约分布式锁", zap.Duration("expiration", expiration))
	return nil
}

// TTL 查询当前实例持有锁的剩余租期；未持有或已过期时返回 ErrLockNotHeld，无过期时间返回 -1。
func (dl *distributedLock) TTL(ctx context.Context) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	dl.mu.Lock()
	defer dl.mu.Unlock()

	result, err := ttlScript.Run(ctx, dl.client, []string{dl.key}, dl.value).Result()
	if err != nil {
		return 0, fmt.Errorf("查询锁 TTL 失败: %w", err)
	}
	pttl, err := evalInt64(result)
	if err != nil {
		return 0, err
	}
	if pttl == -2 {
		dl.locked = false
		return 0, ErrLockNotHeld
	}
	if pttl == -1 {
		return -1, nil
	}
	return time.Duration(pttl) * time.Millisecond, nil
}

// IsLocked 检查锁是否被当前实例持有
func (dl *distributedLock) IsLocked() bool {
	dl.mu.Lock()
	defer dl.mu.Unlock()
	return dl.isLockedInternal()
}

// isLockedInternal 内部实现，不加锁检查
func (dl *distributedLock) isLockedInternal() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	// 检查锁是否存在且值匹配
	value, err := dl.client.Get(ctx, dl.key).Result()
	if err != nil {
		// 锁不存在或获取失败
		return false
	}

	return value == dl.value
}

// startAutoRenewLocked 启动自动续约，调用方需持有 dl.mu。
func (dl *distributedLock) startAutoRenewLocked() {
	dl.stopAutoRenewLocked() // 确保没有重复启动
	if dl.options.DisableAutoRenew {
		return
	}

	// 续约使用独立上下文，避免 Lock 返回后其上下文取消导致续约失效
	renewCtx, cancel := context.WithCancel(context.Background())
	dl.renewCancel = cancel

	expiration := dl.options.Expiration
	renewInterval := calcRenewInterval(expiration)
	lostOnce := &sync.Once{}
	deadline := time.Now().Add(expiration)
	dl.scheduleAutoRenewLocked(renewCtx, expiration, renewInterval, renewInterval, deadline, lostOnce)
}

func calcRenewInterval(expiration time.Duration) time.Duration {
	renewInterval := expiration / 3
	if renewInterval < 50*time.Millisecond {
		renewInterval = expiration / 2
		if renewInterval > 50*time.Millisecond {
			renewInterval = 50 * time.Millisecond
		}
		if renewInterval < 10*time.Millisecond {
			renewInterval = 10 * time.Millisecond
		}
	}
	return renewInterval
}

func calcRenewRPCTimeout(expiration time.Duration) time.Duration {
	rpcTimeout := expiration / 2
	if rpcTimeout < 200*time.Millisecond {
		rpcTimeout = 200 * time.Millisecond
	}
	if rpcTimeout > 3*time.Second {
		rpcTimeout = 3 * time.Second
	}
	return rpcTimeout
}

func (dl *distributedLock) scheduleAutoRenewLocked(renewCtx context.Context, expiration, renewInterval, delay time.Duration, deadline time.Time, lostOnce *sync.Once) {
	dl.renewTimer = time.AfterFunc(delay, func() {
		if renewCtx.Err() != nil {
			return
		}

		attemptStart := time.Now()
		rpcCtx, rpcCancel := context.WithTimeout(renewCtx, calcRenewRPCTimeout(expiration))
		err := dl.Renew(rpcCtx, expiration)
		rpcCancel()
		if err != nil {
			dl.logger.Error("自动续约失败", zap.Error(err))
			expired := time.Now().After(deadline)
			var lostCB func()
			dl.mu.Lock()
			if renewCtx.Err() != nil {
				dl.mu.Unlock()
				return
			}
			// 若锁已确认丢失或本地已超过租期 deadline，停止续约并清理持有标记；否则按短退避继续重试
			if errors.Is(err, ErrLockNotHeld) || expired {
				dl.locked = false
				dl.stopAutoRenewLocked()
				lostCB = dl.options.OnLockLost
				dl.mu.Unlock()
				if lostCB != nil {
					lostOnce.Do(lostCB)
				}
				return
			}
			retryWait := renewInterval / 2
			if retryWait > 200*time.Millisecond {
				retryWait = 200 * time.Millisecond
			}
			if retryWait < 20*time.Millisecond {
				retryWait = 20 * time.Millisecond
			}
			if remaining := time.Until(deadline); remaining > 0 && retryWait > remaining {
				retryWait = remaining
				if retryWait < 10*time.Millisecond {
					retryWait = 10 * time.Millisecond
				}
			}
			dl.scheduleAutoRenewLocked(renewCtx, expiration, renewInterval, retryWait, deadline, lostOnce)
			dl.mu.Unlock()
			return
		}

		newDeadline := attemptStart.Add(expiration)
		dl.mu.Lock()
		defer dl.mu.Unlock()
		if renewCtx.Err() != nil {
			return
		}
		dl.scheduleAutoRenewLocked(renewCtx, expiration, renewInterval, renewInterval, newDeadline, lostOnce)
	})
}

// stopAutoRenewLocked 停止自动续约，调用方需持有 dl.mu。
func (dl *distributedLock) stopAutoRenewLocked() {
	if dl.renewCancel != nil {
		dl.renewCancel()
		dl.renewCancel = nil
	}
	if dl.renewTimer != nil {
		dl.renewTimer.Stop()
		dl.renewTimer = nil
	}
}

// generateUniqueValue 生成唯一的锁值
func generateUniqueValue() (string, error) {
	// 生成16字节的随机数据
	b := make([]byte, 16)
	_, err := rand.Read(b)
	if err != nil {
		return "", err
	}

	// 使用base64编码
	return base64.StdEncoding.EncodeToString(b), nil
}

// WithLock 使用分布式锁执行函数，自动处理锁的获取和释放
func (rc *Client) WithLock(ctx context.Context, key string, fn func() error, opts ...*LockOptions) error {
	lock := rc.NewDistributedLock(key, opts...)

	// 获取锁
	if err := lock.Lock(ctx); err != nil {
		return fmt.Errorf("获取锁失败: %w", err)
	}

	// 确保锁被释放
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := lock.Unlock(unlockCtx); err != nil {
			// 记录错误但不中断程序执行
			xlog.Jupiter().Error("释放锁失败",
				zap.String("key", key),
				zap.Error(err))
		}
	}()

	// 执行函数
	return fn()
}

// WithLockContext 使用分布式锁执行函数；当后台自动续约确认锁丢失时取消 lockCtx 通知业务中止。
func (rc *Client) WithLockContext(ctx context.Context, key string, fn func(lockCtx context.Context) error, opts ...*LockOptions) error {
	lockCtx, cancelLock := context.WithCancel(ctx)
	defer cancelLock()

	var mergedOpts LockOptions
	if len(opts) > 0 && opts[0] != nil {
		mergedOpts = *opts[0]
	}
	userLost := mergedOpts.OnLockLost
	mergedOpts.OnLockLost = func() {
		cancelLock()
		if userLost != nil {
			userLost()
		}
	}

	lock := rc.NewDistributedLock(key, &mergedOpts)
	if err := lock.Lock(ctx); err != nil {
		return fmt.Errorf("获取锁失败: %w", err)
	}

	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := lock.Unlock(unlockCtx); err != nil {
			xlog.Jupiter().Error("释放锁失败",
				zap.String("key", key),
				zap.Error(err))
		}
	}()

	return fn(lockCtx)
}

// TryWithLock 尝试使用分布式锁执行函数，非阻塞
func (rc *Client) TryWithLock(ctx context.Context, key string, fn func() error, opts ...*LockOptions) (bool, error) {
	lock := rc.NewDistributedLock(key, opts...)

	// 尝试获取锁
	acquired, err := lock.TryLock(ctx)
	if err != nil {
		return false, fmt.Errorf("尝试获取锁失败: %w", err)
	}

	if !acquired {
		return false, nil
	}

	// 确保锁被释放
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := lock.Unlock(unlockCtx); err != nil {
			// 记录错误但不中断程序执行
			xlog.Jupiter().Error("释放锁失败",
				zap.String("key", key),
				zap.Error(err))
		}
	}()

	// 执行函数
	err = fn()
	return true, err
}
