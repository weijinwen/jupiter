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

package resty

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/spf13/cast"
	"github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/ecode"
	"github.com/weijinwen/jupiter/pkg/util/xdebug"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
)

// Config ...
type (
	// Config options
	Config struct {
		// Debug 开关
		Debug bool `json:"debug" toml:"debug"` // debug开关
		// 指标采集开关
		EnableMetric bool `json:"enableMetric" toml:"enableMetric"` // 指标采集开关

		// 失败重试次数
		RetryCount int `json:"retryCount" toml:"retryCount"` // 重试次数
		// 失败重试的间隔时间
		RetryWaitTime time.Duration `json:"retryWaitTime" toml:"retryWaitTime"` // 重试间隔时间
		// 失败重试的最贱等待时间
		RetryMaxWaitTime time.Duration `json:"retryMaxWaitTime" toml:"retryMaxWaitTime"` // 重试最大间隔时间
		// 目标服务地址
		Addr string `json:"addr" toml:"addr"` // 目标地址
		// 请求超时时间
		Timeout time.Duration `json:"timeout" toml:"timeout" `
		// 收到响应以后是否立即关闭连接
		CloseConnection bool `json:"closeConnection" toml:"closeConnection" `
		// 慢日志阈值
		SlowThreshold time.Duration `json:"slowThreshold" toml:"slowThreshold"` // slowlog 时间阈
		// 访问日志开关
		EnableAccessLog bool `json:"enableAccessLog" toml:"enableAccessLog"`

		// 默认请求头，每次请求都会带上
		Headers map[string]string `json:"headers" toml:"headers"`
		// Bearer Token 认证；与 Username/Password 二选一，优先生效
		AuthToken string `json:"authToken" toml:"authToken"`
		// HTTP Basic 认证用户名
		Username string `json:"username" toml:"username"`
		// HTTP Basic 认证密码
		Password string `json:"password" toml:"password"`

		// 重试条件，返回 true 时触发重试，直到达到 RetryCount 次数
		RetryCondition resty.RetryConditionFunc `json:"-" toml:"-"`

		// 连接池与拨号超时配置
		MaxIdleConns        int           `json:"maxIdleConns" toml:"maxIdleConns"`
		MaxIdleConnsPerHost int           `json:"maxIdleConnsPerHost" toml:"maxIdleConnsPerHost"`
		MaxConnsPerHost     int           `json:"maxConnsPerHost" toml:"maxConnsPerHost"`
		IdleConnTimeout     time.Duration `json:"idleConnTimeout" toml:"idleConnTimeout"`
		DialTimeout         time.Duration `json:"dialTimeout" toml:"dialTimeout"`
		TLSHandshakeTimeout time.Duration `json:"tlsHandshakeTimeout" toml:"tlsHandshakeTimeout"`

		// TLS 与代理配置
		TLSInsecureSkipVerify bool   `json:"tlsInsecureSkipVerify" toml:"tlsInsecureSkipVerify"`
		TLSCACertFile         string `json:"tlsCACertFile" toml:"tlsCACertFile"`
		TLSCertFile           string `json:"tlsCertFile" toml:"tlsCertFile"`
		TLSKeyFile            string `json:"tlsKeyFile" toml:"tlsKeyFile"`
		ProxyURL              string `json:"proxyURL" toml:"proxyURL"`

		// 重定向、认证方案与默认安全重试条件
		MaxRedirects                int    `json:"maxRedirects" toml:"maxRedirects"`
		AuthScheme                  string `json:"authScheme" toml:"authScheme"`
		EnableDefaultRetryCondition bool   `json:"enableDefaultRetryCondition" toml:"enableDefaultRetryCondition"`

		clientHooks []func(*resty.Client)
		// 日志
		logger *zap.Logger
		// 配置名称
		Name string `json:"name"`
	}
)

// StdConfig 返回标准配置
func StdConfig(name string) *Config {
	return RawConfig(constant.ConfigKey("resty." + name))
}

// RawConfig 返回配置
func RawConfig(key string) *Config {
	config := DefaultConfig()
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

// WithLogger 设置自定义日志器，返回 Config 以便链式调用。
func (config *Config) WithLogger(logger *zap.Logger) *Config {
	if logger != nil {
		config.logger = logger
	}
	return config
}

// WithClientHook 追加自定义 resty.Client 初始化钩子，返回 Config 以便链式调用。
func (config *Config) WithClientHook(fn func(*resty.Client)) *Config {
	if fn != nil {
		config.clientHooks = append(config.clientHooks, fn)
	}
	return config
}

func (config *Config) sanitized() Config {
	copied := *config
	if copied.AuthToken != "" {
		copied.AuthToken = "***"
	}
	if copied.Password != "" {
		copied.Password = "***"
	}
	if copied.ProxyURL != "" {
		copied.ProxyURL = sanitizeProxyURL(copied.ProxyURL)
	}
	if len(copied.Headers) > 0 {
		headers := make(map[string]string, len(copied.Headers))
		for k, v := range copied.Headers {
			if isSensitiveHeader(k) && v != "" {
				headers[k] = "***"
			} else {
				headers[k] = v
			}
		}
		copied.Headers = headers
	}
	return copied
}

func sanitizeProxyURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "***"
	}
	return u.Redacted()
}

func isIdempotentMethod(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}

// DefaultRetryCondition 默认安全重试条件：
// 仅对幂等 HTTP 方法（GET/HEAD/OPTIONS/PUT/DELETE）在非上下文取消的网络错误、HTTP 429 或 5xx 时重试。
func DefaultRetryCondition(r *resty.Response, err error) bool {
	if r == nil || r.Request == nil || !isIdempotentMethod(r.Request.Method) {
		return false
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false
		}
		return true
	}
	code := r.StatusCode()
	return code == http.StatusTooManyRequests || code >= http.StatusInternalServerError
}

func isSensitiveHeader(key string) bool {
	switch strings.ToLower(key) {
	case "authorization", "proxy-authorization", "x-api-key", "api-key", "x-auth-token", "cookie", "set-cookie":
		return true
	default:
		return false
	}
}

// DefaultConfig 返回默认配置
func DefaultConfig() *Config {
	return &Config{
		Debug:        false,
		EnableMetric: true,

		RetryCount:       0,
		RetryWaitTime:    cast.ToDuration("100ms"),
		RetryMaxWaitTime: cast.ToDuration("2000ms"),
		Addr:                "",
		SlowThreshold:       cast.ToDuration("500ms"),
		Timeout:             cast.ToDuration("3000ms"),
		EnableAccessLog:     false,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     90 * time.Second,
		DialTimeout:         5 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxRedirects:        0,

		logger: xlog.Jupiter().Named(ecode.ModeClientResty),
		Name:   "default",
	}
}
