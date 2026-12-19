package governor

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/server"
	"github.com/weijinwen/jupiter/pkg/util/xnet"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

const (
	defaultReadHeaderTimeout = 5 * time.Second
	defaultReadTimeout       = 10 * time.Second
	defaultWriteTimeout      = 10 * time.Second
	defaultIdleTimeout       = 60 * time.Second
)

// Server ...
type Server struct {
	*http.Server
	listener net.Listener
	*Config
}

func newServer(config *Config) *Server {
	handler := sensitiveAuthMiddleware(config, DefaultServeMux)
	httpServer := &http.Server{
		Addr:              config.Address(),
		Handler:           handler,
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		ReadTimeout:       defaultReadTimeout,
		WriteTimeout:      defaultWriteTimeout,
		IdleTimeout:       defaultIdleTimeout,
	}

	s := &Server{
		Server: httpServer,
		Config: config,
	}
	if !config.Enable {
		return s
	}

	network := config.Network
	if network == "" {
		network = "tcp4"
	}
	listener, err := net.Listen(network, config.Address())
	if err != nil {
		xlog.Jupiter().Panic("governor start error", xlog.FieldErr(err))
	}
	s.listener = listener
	return s
}

// Serve ..
func (s *Server) Serve() error {
	if !s.Enable || s.listener == nil {
		return nil
	}
	err := s.Server.Serve(s.listener)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// Stop ..
func (s *Server) Stop() error {
	if s.listener == nil {
		return nil
	}
	return s.Server.Close()
}

// GracefulStop ..
func (s *Server) GracefulStop(ctx context.Context) error {
	if s.listener == nil {
		return nil
	}
	return s.Server.Shutdown(ctx)
}

// Healthz
// TODO(roamerlv):
func (s *Server) Healthz() bool {
	return true
}

// Info ..
func (s *Server) Info() *server.ServiceInfo {
	address := s.Config.Address()
	if s.listener != nil {
		address = xnet.Address(s.listener)
	}
	if s.Config.ServiceAddress != "" {
		address = s.Config.ServiceAddress
	}

	info := server.ApplyOptions(
		server.WithScheme("govern"),
		server.WithAddress(address),
		server.WithKind(constant.ServiceGovernor),
		server.WithMetaData("scheme", "govern"),
	)
	// info.Name = info.Name + "." + ModName
	return &info
}

func sensitiveAuthMiddleware(config *Config, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isSensitivePath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if config.AuthToken != "" {
			if !validBearerToken(r.Header.Get("Authorization"), config.AuthToken) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if !isLoopbackRemote(r.RemoteAddr) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isSensitivePath(path string) bool {
	switch path {
	case "/configs", "/debug/config", "/debug/env", "/metrics":
		return true
	}
	if strings.HasPrefix(path, "/debug/pprof/") {
		return true
	}
	// 定时任务管理端点：可触发任务执行与启停，按敏感端点保护
	return strings.HasPrefix(path, "/worker/")
}

func validBearerToken(header, token string) bool {
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(header[len(prefix):]), []byte(token)) == 1
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
