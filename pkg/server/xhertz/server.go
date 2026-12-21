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
	"crypto/tls"
	"errors"
	"net"
	"sync"

	hzapp "github.com/cloudwego/hertz/pkg/app"
	hzserver "github.com/cloudwego/hertz/pkg/app/server"
	hzconfig "github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/network/standard"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/ecode"
	"github.com/weijinwen/jupiter/pkg/server"
	"github.com/weijinwen/jupiter/pkg/util/xnet"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

// Server ...
type Server struct {
	*hzserver.Hertz
	config   *Config
	listener net.Listener

	mu       sync.Mutex
	started  bool
	stopped  bool
	stopOnce sync.Once
	stopErr  error
}

func newServer(config *Config) *Server {
	cfg := *config
	if cfg.logger == nil {
		cfg.logger = xlog.Jupiter().With(xlog.FieldMod(ModName))
	}

	// 先校验证书再监听端口，避免 TLS 加载失败时泄漏已占用的 listener。
	var tlsCfg *tls.Config
	if cfg.enableTLS() {
		tlsCfg = cfg.loadTLS()
	}

	listener, err := net.Listen("tcp", cfg.Address())
	if err != nil {
		cfg.logger.Panic("new xhertz server err",
			xlog.FieldErrKind(ecode.ErrKindListenErr), xlog.FieldErr(err))
	}
	if tcpAddr, ok := listener.Addr().(*net.TCPAddr); ok {
		cfg.Port = tcpAddr.Port
	}

	// 自定义 listener 必须搭配 standard transporter，netpoll 不支持外部 listener。
	options := []hzconfig.Option{
		hzserver.WithListener(listener),
		hzserver.WithTransport(standard.NewTransporter),
		hzserver.WithReadTimeout(cfg.ReadTimeout),
		hzserver.WithWriteTimeout(cfg.WriteTimeout),
		hzserver.WithIdleTimeout(cfg.IdleTimeout),
	}
	if cfg.ShutdownTimeout > 0 {
		options = append(options, hzserver.WithExitWaitTime(cfg.ShutdownTimeout))
	}
	if tlsCfg != nil {
		// WithTLS 会自动切换到 standard 传输层（netpoll 不支持 TLS）
		options = append(options, hzserver.WithTLS(tlsCfg))
	}
	h := hzserver.New(options...)
	newHertzLogger(cfg.logger, cfg.Mode)
	return &Server{
		Hertz:    h,
		config:   &cfg,
		listener: listener,
	}
}

// Upgrade protocol to WebSocket
func (s *Server) Upgrade(ws *WebSocket) {
	s.GET(ws.Pattern, func(ctx context.Context, rc *hzapp.RequestContext) {
		ws.Upgrade(rc)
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

	for _, route := range s.Hertz.Routes() {
		s.config.logger.Info("add route", xlog.FieldMethod(route.Method), xlog.String("path", route.Path))
	}
	return s.Hertz.Run()
}

// Stop implements server.Server interface
// it will terminate hertz server immediately
func (s *Server) Stop() error {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopped = true
		started := s.started
		s.mu.Unlock()
		if !started {
			// 尚未启动或已停止：直接关闭预创建的 listener（已关闭时忽略错误）
			if err := s.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				s.stopErr = err
			}
			return
		}
		s.stopErr = s.Hertz.Close()
	})
	return s.stopErr
}

// GracefulStop implements server.Server interface
// it will stop hertz server gracefully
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
		err := s.Hertz.Shutdown(ctx)
		if err != nil {
			// Hertz 可能在关闭 listener 前返回，例如注销服务注册失败时。
			if err.Error() == "engine is not running" {
				err = nil
			}
			if closeErr := s.listener.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
				err = errors.Join(err, closeErr)
			}
		}
		s.stopErr = err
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
	return &info
}

// Healthz ...
func (s *Server) Healthz() bool {
	return true
}
