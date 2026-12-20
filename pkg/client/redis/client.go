package redis

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"
	"github.com/samber/lo"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/ecode"
	"github.com/weijinwen/jupiter/pkg/core/hooks"
	"go.uber.org/zap"

	"github.com/weijinwen/jupiter/pkg/core/singleton"
	"github.com/weijinwen/jupiter/pkg/util/xdebug"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

var singletonMu sync.Mutex

type Client struct {
	redis.UniversalClient
	config *Config
}

// Close 关闭底层 Redis 客户端连接池并从统计注册表中移除。
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	instances.Delete(c)
	if c.UniversalClient == nil {
		return nil
	}
	return c.UniversalClient.Close()
}

// Singleton returns a singleton client conn.
func (config *Config) Singleton() (*Client, error) {
	name := config.name
	if name == "" {
		name = "default"
	}
	if val, ok := singleton.Load(constant.ModuleClientRedis, name); ok && val != nil {
		return val.(*Client), nil
	}

	singletonMu.Lock()
	defer singletonMu.Unlock()

	if val, ok := singleton.Load(constant.ModuleClientRedis, name); ok && val != nil {
		return val.(*Client), nil
	}

	cc, err := config.Build()
	if err != nil {
		xlog.Jupiter().Error("build redis client failed", zap.Error(err))
		return nil, err
	}
	singleton.Store(constant.ModuleClientRedis, name, cc)
	hooks.Register(hooks.Stage_AfterStop, func() {
		_ = cc.Close()
	})
	return cc, nil
}

// MustSingleton panics when error found.
func (config *Config) MustSingleton() *Client {
	return lo.Must(config.Singleton())
}

// MustBuild panics when error found.
func (config *Config) MustBuild() *Client {
	return lo.Must(config.Build())
}

// Build ..
func (config *Config) Build() (*Client, error) {
	if xdebug.IsDevelopmentMode() {
		xdebug.PrettyJsonPrint("redis's config: "+config.name, config.sanitized())
	}
	if len(config.Addr) <= 0 {
		return nil, errors.New("cluster redis addr is empty")
	}
	cc, err := config.build()
	if err != nil {
		xlog.Jupiter().Error("build redis cluster client failed", zap.Error(err))
		return nil, err
	}
	return cc, nil
}

func (config *Config) build() (*Client, error) {
	cfgCopy := *config
	if cfgCopy.name == "" {
		cfgCopy.name = "default"
	}
	if len(config.Addr) > 0 {
		cfgCopy.Addr = append([]string(nil), config.Addr...)
	}
	if len(config.optionHooks) > 0 {
		cfgCopy.optionHooks = append([]func(*redis.UniversalOptions){}, config.optionHooks...)
	}
	logger := cfgCopy.logger
	if logger == nil {
		logger = xlog.Jupiter().Named(ecode.ModClientRedis)
		cfgCopy.logger = logger
	}

	tlsCfg, err := cfgCopy.buildTLSConfig()
	if err != nil {
		if strings.EqualFold(cfgCopy.OnDialError, "panic") {
			logger.Panic("redis tls config err: " + err.Error())
		}
		logger.Error("redis tls config err", xlog.FieldErr(err))
		return nil, err
	}

	opts := &redis.UniversalOptions{
		Addrs:            cfgCopy.Addr,
		ClientName:       cfgCopy.ClientName,
		Protocol:         cfgCopy.Protocol,
		Username:         cfgCopy.Username,
		Password:         cfgCopy.Password,
		DB:               cfgCopy.DB,
		MasterName:       cfgCopy.MasterName,
		SentinelUsername: cfgCopy.SentinelUsername,
		SentinelPassword: cfgCopy.SentinelPassword,
		MaxRetries:       cfgCopy.MaxRetries,
		DialTimeout:      cfgCopy.DialTimeout,
		ReadTimeout:      cfgCopy.ReadTimeout,
		WriteTimeout:     cfgCopy.WriteTimeout,
		PoolTimeout:      cfgCopy.PoolTimeout,
		ConnMaxIdleTime:  cfgCopy.IdleTimeout,
		ConnMaxLifetime:  cfgCopy.ConnMaxLifetime,
		PoolSize:         cfgCopy.PoolSize,
		MinIdleConns:     cfgCopy.MinIdleConns,
		MaxIdleConns:     cfgCopy.MaxIdleConns,
		MaxActiveConns:   cfgCopy.MaxActiveConns,
		TLSConfig:        tlsCfg,
		IsClusterMode:    cfgCopy.IsClusterMode,
		ReadOnly:         cfgCopy.ReadOnly,
		RouteByLatency:   cfgCopy.RouteByLatency,
		RouteRandomly:    cfgCopy.RouteRandomly,
		MaxRedirects:     cfgCopy.MaxRedirects,
	}
	for _, fn := range cfgCopy.optionHooks {
		fn(opts)
	}

	stubClient := redis.NewUniversalClient(opts)

	// 指标/慢日志/调试/访问日志按客户端挂载一次即可，
	// 多地址场景用逗号拼接作为地址标签，避免每个地址重复挂载整条 hook 链。
	addrLabel := strings.Join(cfgCopy.Addr, ",")
	stubClient.AddHook(fixedInterceptor(cfgCopy.name, addrLabel, &cfgCopy, logger))
	if cfgCopy.EnableMetric {
		stubClient.AddHook(metricInterceptor(cfgCopy.name, addrLabel, &cfgCopy, logger))
	}
	if cfgCopy.Debug {
		stubClient.AddHook(debugInterceptor(cfgCopy.name, addrLabel, &cfgCopy, logger))
	}
	if cfgCopy.EnableAccessLog {
		stubClient.AddHook(accessInterceptor(cfgCopy.name, addrLabel, &cfgCopy, logger))
	}

	if err := stubClient.Ping(context.Background()).Err(); err != nil {
		_ = stubClient.Close()
		if strings.EqualFold(cfgCopy.OnDialError, "panic") {
			logger.Panic("redis stub client start err: " + err.Error())
		}
		logger.Error("redis stub client start err", xlog.FieldErr(err))
		return nil, err
	}

	cc := &Client{
		UniversalClient: stubClient,
		config:          &cfgCopy,
	}
	registerInstance(cc, cfgCopy.name)
	return cc, nil
}

// getConfig 获取客户端配置
func (c *Client) getConfig() (*Config, error) {
	if c.config == nil {
		return nil, errors.New("客户端配置未初始化")
	}
	return c.config, nil
}
