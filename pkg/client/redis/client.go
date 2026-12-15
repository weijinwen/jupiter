package redis

import (
	"context"
	"errors"
	"strings"

	"github.com/redis/go-redis/v9"
	"github.com/samber/lo"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/ecode"
	"go.uber.org/zap"

	"github.com/weijinwen/jupiter/pkg/core/singleton"
	"github.com/weijinwen/jupiter/pkg/util/xdebug"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

type Client struct {
	redis.UniversalClient
	config *Config
}

// Singleton returns a singleton client conn.
func (config *Config) Singleton() (*Client, error) {
	if val, ok := singleton.Load(constant.ModuleClientRedis, config.name); ok && val != nil {
		return val.(*Client), nil
	}

	cc, err := config.Build()
	if err != nil {
		xlog.Jupiter().Error("build redis client failed", zap.Error(err))
		return nil, err
	}
	singleton.Store(constant.ModuleClientRedis, config.name, cc)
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
		xdebug.PrettyJsonPrint("redis's config: "+config.name, config)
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
	logger := config.logger
	if logger == nil {
		logger = xlog.Jupiter().Named(ecode.ModClientRedis)
	}

	stubClient := redis.NewUniversalClient(&redis.UniversalOptions{
		Addrs:           config.Addr,
		Username:        config.Username,
		Password:        config.Password,
		DB:              config.DB,
		MaxRetries:      config.MaxRetries,
		DialTimeout:     config.DialTimeout,
		ReadTimeout:     config.ReadTimeout,
		WriteTimeout:    config.WriteTimeout,
		ConnMaxIdleTime: config.IdleTimeout,
		PoolSize:        config.PoolSize,
		MinIdleConns:    config.MinIdleConns,
	})

	// 指标/慢日志/调试/访问日志按客户端挂载一次即可，
	// 多地址场景用逗号拼接作为地址标签，避免每个地址重复挂载整条 hook 链。
	addrLabel := strings.Join(config.Addr, ",")
	stubClient.AddHook(fixedInterceptor(config.name, addrLabel, config, logger))
	if config.EnableMetric {
		stubClient.AddHook(metricInterceptor(config.name, addrLabel, config, logger))
	}
	if config.Debug {
		stubClient.AddHook(debugInterceptor(config.name, addrLabel, config, logger))
	}
	if config.EnableAccessLog {
		stubClient.AddHook(accessInterceptor(config.name, addrLabel, config, logger))
	}

	if err := stubClient.Ping(context.Background()).Err(); err != nil {
		_ = stubClient.Close()
		if config.OnDialError == "panic" {
			logger.Panic("redis stub client start err: " + err.Error())
		}
		logger.Error("redis stub client start err", xlog.FieldErr(err))
		return nil, err
	}

	// 同名实例重建时关闭旧连接池，避免泄漏。
	if old, loaded := instances.Swap(config.name, &storeRedis{Client: stubClient}); loaded {
		if oldStore, ok := old.(*storeRedis); ok && oldStore.Client != nil && oldStore.Client != stubClient {
			_ = oldStore.Client.Close()
		}
	}
	return &Client{
		UniversalClient: stubClient,
		config:          config,
	}, nil
}

// getConfig 获取客户端配置
func (c *Client) getConfig() (*Config, error) {
	if c.config == nil {
		return nil, errors.New("客户端配置未初始化")
	}
	return c.config, nil
}
