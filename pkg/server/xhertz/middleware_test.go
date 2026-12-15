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
	"net/http"
	"testing"

	hzapp "github.com/cloudwego/hertz/pkg/app"
	hzserver "github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestRecoverMiddleware_NonErrorPanic(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)

	h := hzserver.New()
	h.Use(recoverMiddleware(logger, 0))
	h.GET("/panic", func(c context.Context, rc *hzapp.RequestContext) {
		panic("boom")
	})

	w := ut.PerformRequest(h.Engine, http.MethodGet, "http://example.com/panic", nil)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	entries := logs.FilterMessage("access").All()
	require.Len(t, entries, 1)
	ctxMap := entries[0].ContextMap()
	assert.Equal(t, "boom", ctxMap["err"])
	assert.Equal(t, "GET", ctxMap["method"])
	assert.Equal(t, "/panic", ctxMap["path"])
	assert.Equal(t, "example.com", ctxMap["host"])
	assert.Equal(t, int64(http.StatusInternalServerError), ctxMap["code"])
}

func TestRecoverMiddleware_ErrorPanic(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)

	h := hzserver.New()
	h.Use(recoverMiddleware(logger, 0))
	h.GET("/panic", func(c context.Context, rc *hzapp.RequestContext) {
		panic(assert.AnError)
	})

	w := ut.PerformRequest(h.Engine, http.MethodGet, "http://example.com/panic", nil)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	entries := logs.FilterMessage("access").All()
	require.Len(t, entries, 1)
	assert.Equal(t, assert.AnError.Error(), entries[0].ContextMap()["err"])
}

func TestRecoverMiddleware_NormalAccessLog(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)

	h := hzserver.New()
	h.Use(recoverMiddleware(logger, 0))
	h.GET("/ok", func(c context.Context, rc *hzapp.RequestContext) {
		_ = rc.Error(assert.AnError)
		rc.String(http.StatusOK, "ok")
	})

	w := ut.PerformRequest(h.Engine, http.MethodGet, "http://example.com/ok", nil)
	assert.Equal(t, http.StatusOK, w.Code)
	entries := logs.FilterMessage("access").All()
	require.Len(t, entries, 1)
	ctxMap := entries[0].ContextMap()
	assert.Equal(t, "GET", ctxMap["method"])
	assert.Equal(t, int64(http.StatusOK), ctxMap["code"])
	assert.Contains(t, ctxMap["err"], assert.AnError.Error())
}

func TestMetricServerInterceptor_FullPathLabel(t *testing.T) {
	h := hzserver.New()
	h.Use(metricServerInterceptor())
	h.GET("/users/:id", func(c context.Context, rc *hzapp.RequestContext) {
		rc.String(http.StatusOK, "ok")
	})

	w := ut.PerformRequest(h.Engine, http.MethodGet, "http://example.com/users/123", nil)
	assert.Equal(t, http.StatusOK, w.Code)
}
