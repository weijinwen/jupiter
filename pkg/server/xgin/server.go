// Copyright 2020 Douyu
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
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/ecode"
	"github.com/weijinwen/jupiter/pkg/server"
	"github.com/weijinwen/jupiter/pkg/util/xnet"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

const defaultReadHeaderTimeout = 5 * time.Second

var ginGlobalMu sync.Mutex

// Server ...
type Server struct {
	*gin.Engine
	Server   *http.Server
	config   *Config
	listener net.Listener

	mu       sync.Mutex
	started  bool
	stopped  bool
	stopOnce sync.Once
	stopErr  error
}

func resolveReadHeaderTimeout(cfg *Config) time.Duration {
	if cfg.ReadHeaderTimeout > 0 {
		return cfg.ReadHeaderTimeout
	}
	if cfg.ReadTimeout > 0 {
		return cfg.ReadTimeout
	}
	return defaultReadHeaderTimeout
}

func newServer(config *Config) *Server {
	cfg := *config
	if cfg.logger == nil {
		cfg.logger = xlog.Jupiter().With(xlog.FieldMod(ModName))
	}
	if cfg.Mode == "" {
		cfg.Mode = gin.ReleaseMode
	}

	// 先校验证书再监听端口，避免 TLS 加载失败时泄漏已占用的 listener。
	var tlsCfg *tls.Config
	if cfg.enableTLS() {
		tlsCfg = cfg.loadTLS()
	}

	listener, err := net.Listen("tcp", cfg.Address())
	if err != nil {
		cfg.logger.Panic("new xgin server err", xlog.FieldErrKind(ecode.ErrKindListenErr), xlog.FieldErr(err))
	}
	if tcpAddr, ok := listener.Addr().(*net.TCPAddr); ok {
		cfg.Port = tcpAddr.Port
	}

	ginGlobalMu.Lock()
	gin.SetMode(cfg.Mode)
	newGinLogger(cfg.logger, cfg.SlowQueryThresholdInMilli).applyGinWriters()
	ginGlobalMu.Unlock()

	s := &Server{
		Engine:   gin.New(),
		config:   &cfg,
		listener: listener,
	}
	s.Server = &http.Server{
		Addr:              cfg.Address(),
		Handler:           s,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		ReadHeaderTimeout: resolveReadHeaderTimeout(&cfg),
		TLSConfig:         tlsCfg,
	}
	return s
}

// Upgrade protocol to WebSocket
func (s *Server) Upgrade(ws *WebSocket) gin.IRoutes {
	return s.GET(ws.Pattern, func(c *gin.Context) {
		ws.Upgrade(c.Writer, c.Request)
	})
}

// Serve implements server.Server interface.
func (s *Server) Serve() error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.started = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.started = false
		s.mu.Unlock()
	}()

	for _, route := range s.Engine.Routes() {
		s.config.logger.Info("add route", xlog.FieldMethod(route.Method), xlog.String("path", route.Path))
	}
	var err error
	if s.Server.TLSConfig != nil {
		err = s.Server.ServeTLS(s.listener, "", "")
	} else {
		err = s.Server.Serve(s.listener)
	}
	if err == http.ErrServerClosed {
		s.config.logger.Info("close gin", xlog.FieldAddr(s.config.Address()))
		return nil
	}

	return err
}

// Stop implements server.Server interface
// it will terminate gin server immediately
func (s *Server) Stop() error {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopped = true
		started := s.started
		s.mu.Unlock()
		if !started {
			if err := s.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				s.stopErr = err
			}
			return
		}
		s.stopErr = s.Server.Close()
	})
	return s.stopErr
}

// GracefulStop implements server.Server interface
// it will stop gin server gracefully
func (s *Server) GracefulStop(ctx context.Context) error {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopped = true
		started := s.started
		s.mu.Unlock()
		if !started {
			if err := s.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				s.stopErr = err
			}
			return
		}
		if s.config.ShutdownTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, s.config.ShutdownTimeout)
			defer cancel()
		}
		s.stopErr = s.Server.Shutdown(ctx)
	})
	return s.stopErr
}

// Info returns server info, used by governor and consumer balancer
func (s *Server) Info() *server.ServiceInfo {
	scheme := "http"
	if s.config.enableTLS() {
		scheme = "https"
	}
	address := xnet.Address(s.listener)
	if s.config.ServiceAddress != "" {
		address = s.config.ServiceAddress
	}
	info := server.ApplyOptions(
		server.WithScheme(scheme),
		server.WithAddress(address),
		server.WithKind(constant.ServiceProvider),
		server.WithMetaData("scheme", scheme),
	)
	// info.Name = info.Name + "." + ModName
	return &info
}

func (s *Server) Healthz() bool {
	return true
}
