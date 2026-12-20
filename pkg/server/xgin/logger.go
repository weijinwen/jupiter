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

package xgin

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type ginLogger struct {
	logger                    *xlog.Logger
	slowQueryThresholdInMilli int64
}

type ginLogWriter struct {
	logger *xlog.Logger
	level  zapcore.Level
}

func (w ginLogWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if msg == "" {
		return len(p), nil
	}
	if ce := w.logger.Check(w.level, msg); ce != nil {
		ce.Write()
	}
	return len(p), nil
}

func newGinLogger(logger *xlog.Logger, slowQueryThresholdInMilli int64) *ginLogger {
	if logger == nil {
		logger = xlog.Jupiter().With(xlog.FieldMod(ModName))
	}
	return &ginLogger{
		logger:                    logger,
		slowQueryThresholdInMilli: slowQueryThresholdInMilli,
	}
}

func (l *ginLogger) begin() time.Time {
	return time.Now()
}

func (l *ginLogger) applyGinWriters() {
	gin.DefaultWriter = ginLogWriter{logger: l.logger, level: zap.InfoLevel}
	gin.DefaultErrorWriter = ginLogWriter{logger: l.logger, level: zap.ErrorLevel}
}

func (l *ginLogger) access(c *gin.Context, beg time.Time) {
	l.logger.Info("access", l.accessFields(c, beg)...)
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

func (l *ginLogger) panic(c *gin.Context, beg time.Time, rec any) {
	err, ok := rec.(error)
	if !ok {
		err = fmt.Errorf("%v", rec)
	}
	if isBrokenPipe(err) {
		c.Error(err) // nolint: errcheck
		c.Abort()
	} else {
		c.AbortWithStatus(http.StatusInternalServerError)
	}

	fields := l.baseFields(beg)
	fields = append(fields,
		zap.String("method", c.Request.Method),
		zap.Int("code", c.Writer.Status()),
		zap.String("host", c.Request.Host),
		zap.String("path", c.Request.URL.Path),
		zap.String("ip", c.ClientIP()),
		zap.ByteString("stack", debug.Stack()),
		zap.String("err", err.Error()),
	)
	l.logger.Error("access", fields...)
}

func (l *ginLogger) accessFields(c *gin.Context, beg time.Time) []xlog.Field {
	fields := l.baseFields(beg)
	fields = append(fields,
		zap.String("method", c.Request.Method),
		zap.Int("code", c.Writer.Status()),
		zap.Int("size", c.Writer.Size()),
		zap.String("host", c.Request.Host),
		zap.String("path", c.Request.URL.Path),
		zap.String("ip", c.ClientIP()),
		zap.String("err", c.Errors.ByType(gin.ErrorTypePrivate).String()),
	)
	return fields
}

func (l *ginLogger) baseFields(beg time.Time) []xlog.Field {
	elapsed := time.Since(beg)
	fields := make([]xlog.Field, 0, 8)
	fields = append(fields, zap.Float64("cost", elapsed.Seconds()))
	if l.slowQueryThresholdInMilli > 0 {
		if cost := int64(elapsed) / 1e6; cost > l.slowQueryThresholdInMilli {
			fields = append(fields, zap.Int64("slow", cost))
		}
	}
	return fields
}
