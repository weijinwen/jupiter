package meilisearch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/meilisearch/meilisearch-go"
	"github.com/samber/lo"
	"github.com/spf13/cast"
	"github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/hooks"
	"github.com/weijinwen/jupiter/pkg/core/singleton"
	"github.com/weijinwen/jupiter/pkg/util/xdebug"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
)

var singletonMu sync.Mutex

type (
	// Config options
	Config struct {
		// 目标服务地址
		Addr                  string        `json:"addr" toml:"addr"` // 目标地址
		ApiKey                string        `json:"apiKey" toml:"apiKey"`
		Timeout               time.Duration `json:"timeout" toml:"timeout" `
		RequestTimeout        time.Duration `json:"requestTimeout" toml:"requestTimeout"`
		KeepAlive             time.Duration `json:"keepAlive" toml:"keepAlive"`
		MaxIdleConns          int           `json:"maxIdleConns" toml:"maxIdleConns"`
		MaxIdleConnsPerHost   int           `json:"maxIdleConnsPerHost" toml:"maxIdleConnsPerHost"`
		IdleConnTimeout       time.Duration `json:"idleConnTimeout" toml:"idleConnTimeout"`
		DisableKeepAlives     bool          `json:"disableKeepAlives" toml:"disableKeepAlives"`
		MaxConnsPerHost       int           `json:"maxConnsPerHost" toml:"maxConnsPerHost"`
		ResponseHeaderTimeout time.Duration `json:"responseHeaderTimeout" toml:"responseHeaderTimeout"`
		// 配置名称
		Name string `json:"name"`
		// Debug 开关
		Debug bool `json:"debug" toml:"debug"`
		// 指标采集开关
		EnableMetric bool `json:"enableMetric" toml:"enableMetric"`
		// 访问日志开关
		EnableAccessLog bool `json:"enableAccessLog" toml:"enableAccessLog"`
		// 慢日志阈值
		SlowThreshold time.Duration `json:"slowThreshold" toml:"slowThreshold"`
		// 创建连接的错误级别，=panic时，如果创建失败，立即panic
		OnDialError string `json:"onDialError" toml:"onDialError"`
		// 重试次数
		Retry int `json:"retry" toml:"retry"`
		// 重试等待时间
		RetryWaitTime time.Duration `json:"retryWaitTime" toml:"retryWaitTime"`
		// 传输压缩编码，支持 "" / "gzip" / "deflate" / "br"
		ContentEncoding string `json:"contentEncoding" toml:"contentEncoding"`
		// 是否跳过 TLS 证书校验
		TLSInsecureSkipVerify bool `json:"tlsInsecureSkipVerify" toml:"tlsInsecureSkipVerify"`
		// 构建客户端时是否执行健康检查探活
		HealthCheckOnBuild bool `json:"healthCheckOnBuild" toml:"healthCheckOnBuild"`

		jsonMarshaler   meilisearch.JSONMarshal
		jsonUnmarshaler meilisearch.JSONUnmarshal
		extraOptions    []meilisearch.Option
	}
)

// WithJSONCodec 设置自定义 JSON 编解码器（如 sonic、go-json）。
func (config *Config) WithJSONCodec(marshal meilisearch.JSONMarshal, unmarshal meilisearch.JSONUnmarshal) *Config {
	config.jsonMarshaler = marshal
	config.jsonUnmarshaler = unmarshal
	return config
}

// WithSDKOptions 追加自定义上游 meilisearch.Option。
func (config *Config) WithSDKOptions(opts ...meilisearch.Option) *Config {
	config.extraOptions = append(config.extraOptions, opts...)
	return config
}

func parseContentEncoding(raw string) (meilisearch.ContentEncoding, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case "gzip":
		return meilisearch.GzipEncoding, nil
	case "deflate":
		return meilisearch.DeflateEncoding, nil
	case "br":
		return meilisearch.BrotliEncoding, nil
	default:
		return "", fmt.Errorf("unsupported contentEncoding: %q", raw)
	}
}

func StdConfig(name string) *Config {
	return RawConfig(constant.ConfigKey("search." + name))
}

// RawConfig 返回配置
func RawConfig(key string) *Config {
	var config = DefaultConfig()
	config.Name = key

	if err := conf.UnmarshalKey(key, &config, conf.TagName("toml")); err != nil {
		if !errors.Is(err, conf.ErrInvalidKey) {
			xlog.Jupiter().Panic("unmarshal config", xlog.FieldName(key), xlog.FieldExtMessage(config.sanitized()))
		}
	}

	if xdebug.IsDevelopmentMode() {
		xdebug.PrettyJsonPrint(key, config.sanitized())
	}
	return config
}

func (config *Config) sanitized() Config {
	copied := *config
	if copied.ApiKey != "" {
		copied.ApiKey = "***"
	}
	return copied
}

func DefaultConfig() *Config {
	return &Config{
		Addr:                  "",
		Timeout:               cast.ToDuration("3000ms"),
		KeepAlive:             cast.ToDuration("30s"),
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   100,
		IdleConnTimeout:       cast.ToDuration("30s"),
		DisableKeepAlives:     false,
		MaxConnsPerHost:       100,
		ResponseHeaderTimeout: cast.ToDuration("30s"),
		Name:                  "default",
		Debug:                 false,
		EnableMetric:          true,
		EnableAccessLog:       false,
		SlowThreshold:         cast.ToDuration("1s"),
		OnDialError:           "panic",
		Retry:                 2,
		RetryWaitTime:         cast.ToDuration("200ms"),
	}
}

func (config *Config) Build() (*Client, error) {
	if config.Addr == "" {
		return nil, errors.New("no addr found")
	}

	enc, err := parseContentEncoding(config.ContentEncoding)
	if err != nil {
		return nil, err
	}

	// 创建自定义传输层
	transport := NewMeiliSearchRoundTripper(config.Name, config)
	var client = http.Client{Transport: transport}
	if config.RequestTimeout > 0 {
		client.Timeout = config.RequestTimeout
	}

	opts := []meilisearch.Option{
		meilisearch.WithAPIKey(config.ApiKey),
		meilisearch.WithCustomClient(&client),
		meilisearch.DisableRetries(),
	}
	if enc != "" {
		opts = append(opts, meilisearch.WithContentEncoding(enc, meilisearch.DefaultCompression))
	}
	if config.jsonMarshaler != nil {
		opts = append(opts, meilisearch.WithCustomJsonMarshaler(config.jsonMarshaler))
	}
	if config.jsonUnmarshaler != nil {
		opts = append(opts, meilisearch.WithCustomJsonUnmarshaler(config.jsonUnmarshaler))
	}
	if len(config.extraOptions) > 0 {
		opts = append(opts, config.extraOptions...)
	}

	meiliClient := meilisearch.New(config.Addr, opts...)
	wrapped := &Client{ServiceManager: meiliClient}

	if config.HealthCheckOnBuild {
		timeout := max(config.Timeout, 5*time.Second)
		if config.RequestTimeout > 0 && config.RequestTimeout < timeout {
			timeout = config.RequestTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		_, err := wrapped.Health(ctx)
		cancel()
		if err != nil {
			wrapped.Close()
			if strings.EqualFold(config.OnDialError, "panic") {
				xlog.Jupiter().Panic("meilisearch health check failed", zap.Error(err))
			}
			return nil, fmt.Errorf("meilisearch health check failed: %w", err)
		}
	}

	// 返回包装后的客户端
	return wrapped, nil
}

func (config *Config) Singleton() (*Client, error) {
	if client, ok := singleton.Load(constant.ModuleClientSearch, config.Name); ok && client != nil {
		return client.(*Client), nil
	}

	singletonMu.Lock()
	defer singletonMu.Unlock()

	if client, ok := singleton.Load(constant.ModuleClientSearch, config.Name); ok && client != nil {
		return client.(*Client), nil
	}

	client, err := config.Build()
	if err != nil {
		xlog.Jupiter().Error("build meilisearch client failed", zap.Error(err))
		return nil, err
	}

	singleton.Store(constant.ModuleClientSearch, config.Name, client)
	hooks.Register(hooks.Stage_AfterStop, func() {
		client.Close()
	})
	return client, nil
}

func (config *Config) MustBuild() *Client {
	return lo.Must(config.Build())
}

func (config *Config) MustSingleton() *Client {
	return lo.Must(config.Singleton())
}
