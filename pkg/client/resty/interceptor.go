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
	"net/url"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/weijinwen/jupiter/pkg/core/metric"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

type ctxReqStartKeyType struct{}

var (
	errSlowCommand = errors.New("http resty slow command")
	ctxReqStartKey = ctxReqStartKeyType{}
)

// registerHooks 挂载指标采集、访问日志与慢日志相关的回调。
func (config *Config) registerHooks(client *resty.Client) {
	client.OnBeforeRequest(func(_ *resty.Client, r *resty.Request) error {
		if r != nil {
			r.SetContext(context.WithValue(r.Context(), ctxReqStartKey, time.Now()))
		}
		return nil
	})
	client.OnError(func(r *resty.Request, err error) {
		config.onError(client, r, err)
	})
	client.OnAfterResponse(config.onAfterResponse)
}

func sanitizeLogURL(rawURL string) string {
	end := len(rawURL)
	if idx := strings.IndexByte(rawURL, '?'); idx >= 0 && idx < end {
		end = idx
	}
	if idx := strings.IndexByte(rawURL, '#'); idx >= 0 && idx < end {
		end = idx
	}
	cleaned := rawURL[:end]
	if strings.ContainsRune(cleaned, '@') {
		if u, err := url.Parse(cleaned); err == nil {
			return u.Redacted()
		}
	}
	return cleaned
}

func resolveMetricServer(c *resty.Client, r *resty.Request) string {
	if c != nil && c.HostURL != "" {
		return c.HostURL
	}
	if r != nil && r.RawRequest != nil && r.RawRequest.Host != "" {
		return r.RawRequest.Host
	}
	return ""
}

// onError 处理请求执行失败（连接失败、超时等，未收到 HTTP 响应）的情况：指标 + 错误日志。
func (config *Config) onError(c *resty.Client, r *resty.Request, err error) {
	method := ""
	addr := ""
	var cost time.Duration
	if r != nil {
		method = r.Method
		if r.URL != "" {
			addr = sanitizeLogURL(r.URL)
		}
		if r.RawRequest != nil && addr == "" {
			addr = r.RawRequest.Host
		}
		if start, ok := r.Context().Value(ctxReqStartKey).(time.Time); ok {
			cost = time.Since(start)
		}
	}
	var respErr *resty.ResponseError
	if errors.As(err, &respErr) && respErr.Response != nil {
		if rt := respErr.Response.Time(); rt > 0 {
			cost = rt
		}
	}

	server := resolveMetricServer(c, r)
	if addr == "" {
		addr = server
	}

	if config.EnableMetric {
		metric.ClientHandleCounter.WithLabelValues(metric.TypeHTTP, config.Name, method, server, "error").Inc()
		metric.ClientHandleHistogram.WithLabelValues(metric.TypeHTTP, config.Name, method, server).Observe(cost.Seconds())
	}

	config.logger.Error("access",
		xlog.FieldErr(err),
		xlog.FieldName(config.Name),
		xlog.FieldMethod(method),
		xlog.FieldAddr(addr),
		xlog.FieldCost(cost),
	)
}

// onAfterResponse 处理已收到 HTTP 响应（含非 2xx）的情况：指标 + 访问日志 + 慢日志。
func (config *Config) onAfterResponse(c *resty.Client, r *resty.Response) error {
	if r == nil || r.Request == nil {
		return nil
	}
	cost := r.Time()
	server := resolveMetricServer(c, r.Request)
	addr := sanitizeLogURL(r.Request.URL)

	if config.EnableMetric {
		metric.ClientHandleCounter.WithLabelValues(metric.TypeHTTP, config.Name, r.Request.Method, server, r.Status()).Inc()
		metric.ClientHandleHistogram.WithLabelValues(metric.TypeHTTP, config.Name, r.Request.Method, server).Observe(cost.Seconds())
	}

	if config.EnableAccessLog {
		config.logger.Info("access",
			xlog.FieldName(config.Name),
			xlog.FieldMethod(r.Request.Method),
			xlog.FieldAddr(addr),
			xlog.FieldCode(int32(r.StatusCode())),
			xlog.FieldCost(cost),
		)
	}

	if config.SlowThreshold > time.Duration(0) && cost > config.SlowThreshold {
		config.logger.Error("slow",
			xlog.FieldErr(errSlowCommand),
			xlog.FieldName(config.Name),
			xlog.FieldMethod(r.Request.Method),
			xlog.FieldCost(cost),
			xlog.FieldAddr(addr),
			xlog.FieldCode(int32(r.StatusCode())),
		)
	}

	return nil
}
