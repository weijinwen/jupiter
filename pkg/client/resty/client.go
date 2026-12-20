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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/samber/lo"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/ecode"
	"github.com/weijinwen/jupiter/pkg/core/hooks"
	"github.com/weijinwen/jupiter/pkg/core/singleton"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
)

var singletonMu sync.Mutex

// Client ...
type Client = resty.Client

func buildTransport(cfg *Config) (*http.Transport, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	var tr *http.Transport
	if ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{}
	}

	if cfg.MaxIdleConns > 0 {
		tr.MaxIdleConns = cfg.MaxIdleConns
	}
	if cfg.MaxIdleConnsPerHost > 0 {
		tr.MaxIdleConnsPerHost = cfg.MaxIdleConnsPerHost
	}
	if cfg.MaxConnsPerHost > 0 {
		tr.MaxConnsPerHost = cfg.MaxConnsPerHost
	}
	if cfg.IdleConnTimeout > 0 {
		tr.IdleConnTimeout = cfg.IdleConnTimeout
	}
	if cfg.TLSHandshakeTimeout > 0 {
		tr.TLSHandshakeTimeout = cfg.TLSHandshakeTimeout
	}
	if cfg.DialTimeout > 0 {
		tr.DialContext = (&net.Dialer{
			Timeout:   cfg.DialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext
	}

	if cfg.TLSInsecureSkipVerify || cfg.TLSCACertFile != "" || cfg.TLSCertFile != "" || cfg.TLSKeyFile != "" {
		if (cfg.TLSCertFile != "") != (cfg.TLSKeyFile != "") {
			return nil, errors.New("resty tlsCertFile and tlsKeyFile must both be provided")
		}
		tlsCfg := &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: cfg.TLSInsecureSkipVerify,
		}
		if cfg.TLSCACertFile != "" {
			cert, err := os.ReadFile(cfg.TLSCACertFile)
			if err != nil {
				return nil, err
			}
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(cert) {
				return nil, errors.New("invalid resty CA certificate PEM")
			}
			tlsCfg.RootCAs = pool
		}
		if cfg.TLSCertFile != "" && cfg.TLSKeyFile != "" {
			pair, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
			if err != nil {
				return nil, err
			}
			tlsCfg.Certificates = []tls.Certificate{pair}
		}
		tr.TLSClientConfig = tlsCfg
	}

	if cfg.ProxyURL != "" {
		parsed, err := url.Parse(cfg.ProxyURL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return nil, fmt.Errorf("invalid proxyURL: %q", sanitizeProxyURL(cfg.ProxyURL))
		}
		tr.Proxy = http.ProxyURL(parsed)
	}

	return tr, nil
}

// Build 组装 resty.Client：连接参数、连接池/TLS/代理、重试策略、认证与默认请求头。
// 指标采集、访问日志、慢日志由 registerHooks（interceptor.go）统一挂载。
func (config *Config) Build() (*resty.Client, error) {
	if config.Addr == "" {
		return nil, errors.New("no addr found")
	}

	cfg := *config
	if len(cfg.Headers) > 0 {
		headers := make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			headers[k] = v
		}
		cfg.Headers = headers
	}
	if len(config.clientHooks) > 0 {
		cfg.clientHooks = append([]func(*resty.Client){}, config.clientHooks...)
	}
	if cfg.logger == nil {
		cfg.logger = xlog.Jupiter().Named(ecode.ModeClientResty)
	}
	if cfg.Name == "" {
		cfg.Name = "default"
	}

	tr, err := buildTransport(&cfg)
	if err != nil {
		return nil, err
	}

	client := resty.New()
	client.SetTransport(tr)
	client.SetBaseURL(cfg.Addr)
	client.SetTimeout(cfg.Timeout)
	client.SetDebug(cfg.Debug)
	client.SetRetryCount(cfg.RetryCount)
	client.SetCloseConnection(cfg.CloseConnection)
	if cfg.MaxRedirects > 0 {
		client.SetRedirectPolicy(resty.FlexibleRedirectPolicy(cfg.MaxRedirects))
	} else {
		client.SetRedirectPolicy(resty.NoRedirectPolicy())
	}

	if cfg.RetryWaitTime != time.Duration(0) {
		client.SetRetryWaitTime(cfg.RetryWaitTime)
	}

	if cfg.RetryMaxWaitTime != time.Duration(0) {
		client.SetRetryMaxWaitTime(cfg.RetryMaxWaitTime)
	}

	if cfg.EnableDefaultRetryCondition {
		client.AddRetryCondition(DefaultRetryCondition)
	}

	if cfg.RetryCondition != nil {
		client.AddRetryCondition(cfg.RetryCondition)
	}

	if len(cfg.Headers) > 0 {
		client.SetHeaders(cfg.Headers)
	}

	if cfg.AuthScheme != "" {
		client.SetAuthScheme(cfg.AuthScheme)
	}

	if cfg.AuthToken != "" {
		client.SetAuthToken(cfg.AuthToken)
	} else if cfg.Username != "" || cfg.Password != "" {
		client.SetBasicAuth(cfg.Username, cfg.Password)
	}

	cfg.registerHooks(client)
	for _, fn := range cfg.clientHooks {
		fn(client)
	}

	return client, nil
}

// Singleton returns a singleton client conn.
func (config *Config) Singleton() (*Client, error) {
	name := config.Name
	if name == "" {
		name = "default"
	}
	if client, ok := singleton.Load(constant.ModuleClientResty, name); ok && client != nil {
		return client.(*Client), nil
	}

	singletonMu.Lock()
	defer singletonMu.Unlock()

	if client, ok := singleton.Load(constant.ModuleClientResty, name); ok && client != nil {
		return client.(*Client), nil
	}

	client, err := config.Build()
	if err != nil {
		xlog.Jupiter().Error("build resty client failed", zap.Error(err))
		return nil, err
	}

	singleton.Store(constant.ModuleClientResty, name, client)
	hooks.Register(hooks.Stage_AfterStop, func() {
		client.GetClient().CloseIdleConnections()
	})

	return client, nil
}

// MustBuild panics when error found.
func (c *Config) MustBuild() *resty.Client {
	return lo.Must(c.Build())
}

// MustSingleton panics when error found.
func (config *Config) MustSingleton() *Client {
	return lo.Must(config.Singleton())
}
