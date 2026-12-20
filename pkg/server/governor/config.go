package governor

import (
	"fmt"
	"os"

	"github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/flag"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

// ModName ..
const ModName = "govern"

// AuthTokenEnv governor 鉴权 token 的环境变量名。
const AuthTokenEnv = "JUPITER_GOVERNOR_AUTH_TOKEN"

// Config ...
type Config struct {
	Host       string
	Port       int
	Network    string `json:"network" toml:"network"`
	logger     *xlog.Logger
	Enable     bool
	IsRegistry bool `json:"isRegistry"`

	// ServiceAddress service address in registry info, default to 'Host:Port'
	ServiceAddress string

	// AuthToken 敏感端点鉴权 token；为空时仅允许本机 loopback 访问
	AuthToken string `json:"authToken" toml:"authToken"`
}

// StdConfig represents Standard gRPC Server config
// which will parse config by conf package,
// panic if no config key found in conf
func StdConfig(name string) *Config {
	return RawConfig(constant.ConfigKey("server." + name))
}

// RawConfig ...
func RawConfig(key string) *Config {
	var config = DefaultConfig()
	if conf.Get(key) == nil {
		return config
	}
	if err := conf.UnmarshalKey(key, &config); err != nil {
		config.logger.Panic("govern server parse config panic",
			xlog.FieldErr(err), xlog.FieldKey(key),
			xlog.FieldValueAny(config.sanitized()),
		)
	}
	return config
}

// sanitized 返回脱敏后的配置副本，避免在日志中暴露 AuthToken。
func (config *Config) sanitized() *Config {
	copied := *config
	if copied.AuthToken != "" {
		copied.AuthToken = "***"
	}
	return &copied
}

// DefaultConfig represents default config
// User should construct config base on DefaultConfig
func DefaultConfig() *Config {
	host := flag.String("host")
	if host == "" {
		host = "127.0.0.1"
	}

	return &Config{
		Enable:     true,
		Host:       host,
		Network:    "tcp4",
		Port:       9093,
		IsRegistry: false,
		AuthToken:  os.Getenv(AuthTokenEnv),
		logger:     xlog.Jupiter().With(xlog.FieldMod(ModName)),
	}
}

// Build ...
func (config *Config) Build() *Server {
	return newServer(config)
}

// Address ...
func (config Config) Address() string {
	return fmt.Sprintf("%s:%d", config.Host, config.Port)
}
