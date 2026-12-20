// Copyright 2023 Douyu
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

package meilisearch

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fatih/color"
	prome "github.com/weijinwen/jupiter/pkg/core/metric"
	"github.com/weijinwen/jupiter/pkg/util/xdebug"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

var knownErrorPrefixes = []string{"meilisearch", "request", "search", "server"}

var staticDocumentSubpaths = map[string]bool{
	"delete-batch": true,
	"fetch":        true,
	"delete":       true,
	"edit":         true,
}

func normalizeMetricPath(rawPath string) string {
	trimmed := strings.Trim(rawPath, "/")
	if trimmed == "" {
		return ""
	}
	parts := strings.Split(trimmed, "/")
	switch parts[0] {
	case "indexes":
		if len(parts) >= 2 {
			parts[1] = ":uid"
		}
		if len(parts) >= 4 && parts[2] == "documents" && !staticDocumentSubpaths[parts[3]] {
			parts[3] = ":id"
			if len(parts) > 4 {
				parts = parts[:4]
			}
		}
	case "tasks":
		if len(parts) >= 2 {
			parts[1] = ":uid"
		}
	case "batches":
		if len(parts) >= 2 {
			parts[1] = ":uid"
		}
	case "keys":
		if len(parts) >= 2 {
			parts[1] = ":id"
		}
	case "webhooks":
		if len(parts) >= 2 {
			parts[1] = ":id"
		}
	case "search-rules":
		if len(parts) >= 2 {
			parts[1] = ":uid"
		}
	case "chats":
		if len(parts) >= 2 {
			parts[1] = ":workspace"
		}
	}
	return strings.Join(parts, "/")
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func getStatement(err string) string {
	for _, prefix := range knownErrorPrefixes {
		if strings.HasPrefix(err, prefix) {
			if idx := strings.Index(err, ":"); idx > 0 {
				return err[:idx]
			}
			return prefix
		}
	}
	return "Unknown"
}

// MeiliSearchRoundTripper 自定义 HTTP 传输层，用于记录指标和日志
type MeiliSearchRoundTripper struct {
	http.Transport
	name   string
	config *Config
}

// NewMeiliSearchRoundTripper 创建新的 MeiliSearch 传输层
func NewMeiliSearchRoundTripper(name string, config *Config) *MeiliSearchRoundTripper {
	rt := &MeiliSearchRoundTripper{
		name:   name,
		config: config,
		Transport: http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   config.Timeout,
				KeepAlive: config.KeepAlive,
			}).DialContext,
			MaxIdleConns:          config.MaxIdleConns,
			MaxIdleConnsPerHost:   config.MaxIdleConnsPerHost,
			IdleConnTimeout:       config.IdleConnTimeout,
			DisableKeepAlives:     config.DisableKeepAlives,
			MaxConnsPerHost:       config.MaxConnsPerHost,
			ResponseHeaderTimeout: config.ResponseHeaderTimeout,
		},
	}
	if config.TLSInsecureSkipVerify {
		rt.Transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return rt
}

// prepareBody 在重试场景下把请求体缓存下来，使每次重试都能重放。
func (h *MeiliSearchRoundTripper) prepareBody(req *http.Request, onClose func()) error {
	if h.config.Retry <= 0 || req.Body == nil || req.Body == http.NoBody {
		return nil
	}
	if req.GetBody != nil {
		return nil
	}

	body, err := io.ReadAll(req.Body)
	if err != nil {
		return err
	}
	if onClose != nil {
		onClose()
	}

	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	req.Body, err = req.GetBody()
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(body))
	return nil
}

func (h *MeiliSearchRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	var (
		addr       = req.URL.Host + req.URL.Path
		metricPath = normalizeMetricPath(req.URL.Path)
		method     = req.Method
		beg        = time.Now()
		origBody   = req.Body
		closeOnce  sync.Once
	)
	closeOrigBody := func() {
		if origBody != nil {
			closeOnce.Do(func() { _ = origBody.Close() })
		}
	}
	defer closeOrigBody()

	if err := h.prepareBody(req, closeOrigBody); err != nil {
		return nil, fmt.Errorf("request body: %w", err)
	}

	var resp *http.Response
	var err error
	maxRetries := max(0, h.config.Retry)
	wait := h.config.RetryWaitTime

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			err = fmt.Errorf("request failed: %w", ctxErr)
			resp = nil
			break
		}

		// 每次尝试都用独立副本，避免上一次尝试消耗掉请求体
		reqCopy := req.Clone(req.Context())
		if req.GetBody != nil {
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				err = fmt.Errorf("request failed: %w", bodyErr)
				resp = nil
				break
			}
			reqCopy.Body = body
		} else if origBody != nil {
			// 所有权移交给底层 http.Transport.RoundTrip，由其负责关闭 origBody
			closeOnce.Do(func() {})
		}

		var reqErr error
		resp, reqErr = h.Transport.RoundTrip(reqCopy)
		if reqErr != nil {
			resp = nil
			err = fmt.Errorf("request failed: %w", reqErr)
			if req.Context().Err() != nil {
				break
			}
		} else if resp.StatusCode >= 500 {
			// 重试前必须释放连接并清空响应，避免泄漏和返回已关闭的响应
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			statusCode := resp.StatusCode
			resp = nil
			err = fmt.Errorf("server error: server error with status code: %d", statusCode)
		} else {
			err = nil
			break
		}

		if attempt == maxRetries {
			break
		}

		sleep := wait
		if wait > 0 {
			jitter := time.Duration(rand.Int64N(int64(wait))) / 2
			sleep = wait + jitter
			wait *= 2
		}
		if ctxErr := sleepWithContext(req.Context(), sleep); ctxErr != nil {
			err = fmt.Errorf("request failed: %w", ctxErr)
			break
		}
	}

	// 如果重试后仍然失败，记录错误
	if err != nil {
		xlog.Jupiter().Error("meilisearch request failed after retries",
			xlog.FieldErr(err),
			xlog.FieldMethod(method),
			xlog.FieldAddr(addr),
			xlog.Int("retryCount", maxRetries),
		)
	}

	var cost = time.Since(beg)
	// 指标采集
	if h.config.EnableMetric {
		if err != nil {
			prome.ClientHandleCounter.WithLabelValues(prome.TypeMeiliSearch, h.name, method, metricPath, getStatement(err.Error())).Inc()
		} else {
			prome.ClientHandleCounter.WithLabelValues(prome.TypeMeiliSearch, h.name, method, metricPath, resp.Status).Inc()
		}
		prome.ClientHandleHistogram.WithLabelValues(prome.TypeMeiliSearch, h.name, method, metricPath).Observe(cost.Seconds())
	}

	statusCode := -1
	if resp != nil {
		statusCode = resp.StatusCode
	}

	if h.config.Debug || xdebug.IsDevelopmentMode() {
		prefix := fmt.Sprintf("[%s:%s]", h.name, req.URL.Host)
		fmt.Printf("%-50s => %s\n", color.GreenString(prefix), color.GreenString("Send: "+method+" | "+req.URL.Path))
	}

	// 访问日志
	if err != nil {
		xlog.Jupiter().Error("access", xlog.FieldErr(err), xlog.FieldMethod(method), xlog.FieldAddr(addr), xlog.FieldCode(int32(statusCode)), xlog.FieldCost(cost))
	} else {
		if h.config.EnableAccessLog {
			xlog.Jupiter().Info("access", xlog.FieldMethod(method), xlog.FieldAddr(addr), xlog.FieldCost(cost), xlog.FieldCode(int32(statusCode)))
		}
	}

	// 慢查询日志
	if h.config.SlowThreshold > time.Duration(0) {
		if cost > h.config.SlowThreshold {
			xlog.Jupiter().Error("slow query", xlog.FieldErr(ErrSlowQuery), xlog.FieldMethod(method), xlog.FieldCost(cost), xlog.FieldAddr(addr), xlog.FieldCode(int32(statusCode)))
		}
	}
	return resp, err
}
