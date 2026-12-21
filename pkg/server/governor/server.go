package governor

import (
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"path"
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
	cfg := *config
	if cfg.logger == nil {
		cfg.logger = xlog.Jupiter().With(xlog.FieldMod(ModName))
	}
	handler := sensitiveAuthMiddleware(&cfg, DefaultServeMux)
	httpServer := &http.Server{
		Addr:              cfg.Address(),
		Handler:           handler,
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		ReadTimeout:       defaultReadTimeout,
		WriteTimeout:      defaultWriteTimeout,
		IdleTimeout:       defaultIdleTimeout,
	}

	s := &Server{
		Server: httpServer,
		Config: &cfg,
	}
	if !cfg.Enable {
		return s
	}

	network := cfg.Network
	if network == "" {
		network = "tcp4"
	}
	listener, err := net.Listen(network, cfg.Address())
	if err != nil {
		cfg.logger.Panic("governor start error", xlog.FieldErr(err))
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
	return s.closeListener(s.Server.Close())
}

// GracefulStop ..
func (s *Server) GracefulStop(ctx context.Context) error {
	if s.listener == nil {
		return nil
	}
	return s.closeListener(s.Server.Shutdown(ctx))
}

func (s *Server) closeListener(err error) error {
	// Serve may not have registered the listener with http.Server yet.
	if closeErr := s.listener.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
		return errors.Join(err, closeErr)
	}
	return err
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

func isSensitivePath(rawPath string) bool {
	// 白名单模型：先规范化路径再判定，仅 /health 公开，其余全部治理端点受保护。
	return path.Clean("/"+rawPath) != "/health"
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
