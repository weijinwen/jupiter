// Copyright 2026 Douyu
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

package xhertz

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	hzapp "github.com/cloudwego/hertz/pkg/app"
	"github.com/weijinwen/jupiter/pkg/core/metric"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
)

const maxMetricAIDLen = 64

func sanitizeMetricAID(raw string) string {
	if raw == "" {
		return ""
	}
	if len(raw) > maxMetricAIDLen {
		return "invalid"
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return "invalid"
		}
	}
	return raw
}

func sanitizeMetricMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodConnect,
		http.MethodOptions, http.MethodTrace:
		return method
	default:
		return "OTHER"
	}
}

func isBrokenPipe(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var ne *net.OpError
	if errors.As(err, &ne) {
		var se *os.SyscallError
		if errors.As(ne.Err, &se) {
			msg := strings.ToLower(se.Error())
			return strings.Contains(msg, "broken pipe") || strings.Contains(msg, "connection reset by peer")
		}
	}
	return false
}

func recoverMiddleware(logger *xlog.Logger, slowQueryThresholdInMilli int64) hzapp.HandlerFunc {
	if logger == nil {
		logger = xlog.Jupiter().With(xlog.FieldMod(ModName))
	}
	return func(c context.Context, ctx *hzapp.RequestContext) {
		beg := time.Now()
		defer func() {
			elapsed := time.Since(beg)
			fields := make([]xlog.Field, 0, 12)
			fields = append(fields, zap.Float64("cost", elapsed.Seconds()))
			if slowQueryThresholdInMilli > 0 {
				if cost := int64(elapsed) / 1e6; cost > slowQueryThresholdInMilli {
					fields = append(fields, zap.Int64("slow", cost))
				}
			}
			if rec := recover(); rec != nil {
				err, ok := rec.(error)
				if !ok {
					err = fmt.Errorf("%v", rec)
				}
				if isBrokenPipe(err) {
					_ = ctx.Error(err)
					ctx.Abort()
				} else {
					ctx.AbortWithStatus(http.StatusInternalServerError)
				}
				fields = append(fields,
					zap.String("method", string(ctx.Method())),
					zap.Int("code", ctx.Response.StatusCode()),
					zap.String("host", string(ctx.Host())),
					zap.String("path", string(ctx.Path())),
					zap.String("ip", ctx.ClientIP()),
					zap.ByteString("stack", debug.Stack()),
					zap.String("err", err.Error()),
				)
				logger.Error("access", fields...)
				return
			}
			fields = append(fields,
				zap.String("method", string(ctx.Method())),
				zap.Int("code", ctx.Response.StatusCode()),
				zap.Int("size", len(ctx.Response.Body())),
				zap.String("host", string(ctx.Host())),
				zap.String("path", string(ctx.Path())),
				zap.String("ip", ctx.ClientIP()),
				zap.String("err", ctx.Errors.String()),
			)
			logger.Info("access", fields...)
		}()
		ctx.Next(c)
	}
}

func metricServerInterceptor() hzapp.HandlerFunc {
	return func(c context.Context, ctx *hzapp.RequestContext) {
		beg := time.Now()
		defer func() {
			path := ctx.FullPath()
			if path == "" {
				path = "unknown"
			}
			method := sanitizeMetricMethod(string(ctx.Method())) + "." + path
			aid := sanitizeMetricAID(string(ctx.GetHeader("AID")))
			metric.ServerHandleHistogram.Observe(time.Since(beg).Seconds(), metric.TypeHTTP, method, aid)
			metric.ServerHandleCounter.Inc(metric.TypeHTTP, method, aid, http.StatusText(ctx.Response.StatusCode()))
		}()
		ctx.Next(c)
	}
}
