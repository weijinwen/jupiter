package redis

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"os"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/spf13/cast"
	"go.uber.org/zap"

	cfg "github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/ecode"
	"github.com/weijinwen/jupiter/pkg/util/xdebug"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

// Config ...
type Config struct {
	Addr     []string `json:"addr" toml:"addr"`
	Username string   `json:"username" toml:"username"`
	Password string   `json:"password" toml:"password"`

	/****** for github.com/redis/go-redis/v9 ******/
	// DB default 0,not recommend
	DB int `json:"db" toml:"db"`
	// PoolSize applies per Stub node and not for the whole Stub.
	PoolSize int `json:"poolSize" toml:"poolSize"`
	// Maximum number of retries before giving up.
	// Default is 3 retries; -1 (not 0) disables retries.
	MaxRetries int `json:"maxRetries" toml:"maxRetries"`
	// Minimum number of idle connections which is useful when establishing
	// new connection is slow.
	MinIdleConns int `json:"minIdleConns" toml:"minIdleConns"`
	// Dial timeout for establishing new connections.
	// Default is 5 seconds.
	DialTimeout time.Duration `json:"dialTimeout" toml:"dialTimeout"`
	// Timeout for socket reads. If reached, commands will fail
	// with a timeout instead of blocking. Use value 0 for no timeout and 0 for default.
	// Default is 3 seconds.
	ReadTimeout time.Duration `json:"readTimeout" toml:"readTimeout"`
	// Timeout for socket writes. If reached, commands will fail
	// with a timeout instead of blocking.
	// Default is ReadTimeout.
	WriteTimeout time.Duration `json:"writeTimeout" toml:"writeTimeout"`
	// Amount of time after which client closes idle connections.
	// Should be less than server's timeout.
	// Default is 5 minutes. -1 disables idle timeout check.
	IdleTimeout time.Duration `json:"idleTimeout" toml:"idleTimeout"`

	// nice option
	Debug bool `json:"debug" toml:"debug"`
	// a require will be recorded if cost bigger than this
	SlowLogThreshold time.Duration `json:"slowThreshold" toml:"slowThreshold"`
	// 指标采集开关
	EnableMetric bool `json:"enableMetric" toml:"enableMetric"`

	// 访问日志开关
	EnableAccessLog bool `json:"enableAccessLog" toml:"enableAccessLog"`

	// OnDialError panic|error
	OnDialError string `json:"level" toml:"level"`

	// 分布式锁配置
	// 默认锁过期时间
	LockDefaultExpiration time.Duration `json:"lockDefaultExpiration" toml:"lockDefaultExpiration"`
	// 默认重试间隔
	LockDefaultRetryDelay time.Duration `json:"lockDefaultRetryDelay" toml:"lockDefaultRetryDelay"`
	// 默认最大重试次数，-1表示无限重试
	LockDefaultMaxRetries int `json:"lockDefaultMaxRetries" toml:"lockDefaultMaxRetries"`
	// 默认获取锁超时时间，0表示不超时
	LockDefaultTimeout time.Duration `json:"lockDefaultTimeout" toml:"lockDefaultTimeout"`

	// Sentinel 哨兵模式配置（MasterName 非空时自动启用 FailoverClient）
	MasterName       string `json:"masterName" toml:"masterName"`
	SentinelUsername string `json:"sentinelUsername" toml:"sentinelUsername"`
	SentinelPassword string `json:"sentinelPassword" toml:"sentinelPassword"`

	// TLS 配置
	EnableTLS             bool   `json:"enableTLS" toml:"enableTLS"`
	TLSCACertFile         string `json:"tlsCACertFile" toml:"tlsCACertFile"`
	TLSCertFile           string `json:"tlsCertFile" toml:"tlsCertFile"`
	TLSKeyFile            string `json:"tlsKeyFile" toml:"tlsKeyFile"`
	TLSInsecureSkipVerify bool   `json:"tlsInsecureSkipVerify" toml:"tlsInsecureSkipVerify"`

	// 连接池与协议/集群高级配置
	PoolTimeout     time.Duration `json:"poolTimeout" toml:"poolTimeout"`
	MaxIdleConns    int           `json:"maxIdleConns" toml:"maxIdleConns"`
	MaxActiveConns  int           `json:"maxActiveConns" toml:"maxActiveConns"`
	ConnMaxLifetime time.Duration `json:"connMaxLifetime" toml:"connMaxLifetime"`
	ClientName      string        `json:"clientName" toml:"clientName"`
	Protocol        int           `json:"protocol" toml:"protocol"`
	IsClusterMode   bool          `json:"isClusterMode" toml:"isClusterMode"`
	ReadOnly        bool          `json:"readOnly" toml:"readOnly"`
	RouteByLatency  bool          `json:"routeByLatency" toml:"routeByLatency"`
	RouteRandomly   bool          `json:"routeRandomly" toml:"routeRandomly"`
	MaxRedirects    int           `json:"maxRedirects" toml:"maxRedirects"`

	optionHooks []func(*redis.UniversalOptions)

	logger *zap.Logger
	name   string
}

// DefaultConfig default config ...
func DefaultConfig() *Config {
	return &Config{
		name:         "default",
		DB:           0,
		PoolSize:     200,
		MinIdleConns: 20,
		DialTimeout:  cast.ToDuration("3s"),
		ReadTimeout:  cast.ToDuration("1s"),
		WriteTimeout: cast.ToDuration("1s"),
		IdleTimeout:  cast.ToDuration("60s"),
		Debug:        false,
		EnableMetric: false,

		EnableAccessLog: false,

		SlowLogThreshold: 0,
		logger:           xlog.Jupiter().Named(ecode.ModClientRedis),
		OnDialError:      "error",
		// 分布式锁默认配置
		LockDefaultExpiration: cast.ToDuration("30s"),
		LockDefaultRetryDelay: cast.ToDuration("100ms"),
		LockDefaultMaxRetries: -1,                    // 无限重试
		LockDefaultTimeout:    cast.ToDuration("0s"), // 不超时
	}
}

// StdConfig 哨兵模式，支持主从结构redis集群
func StdConfig(name string) *Config {
	return RawConfig(constant.ConfigKey("redis", name))
}

func RawConfig(key string) *Config {
	var config = DefaultConfig()

	if err := cfg.UnmarshalKey(key, &config, cfg.TagName("toml")); err != nil {
		if !errors.Is(err, cfg.ErrInvalidKey) {
			config.logger.Panic("unmarshal config:"+key, xlog.FieldErr(err), xlog.FieldName(key), xlog.FieldExtMessage(config.sanitized()))
		}
	}

	config.name = key
	if xdebug.IsDevelopmentMode() {
		xdebug.PrettyJsonPrint(key, config.sanitized())
	}

	return config
}

// WithLogger 设置自定义日志器，返回 Config 以便链式调用。
func (config *Config) WithLogger(logger *zap.Logger) *Config {
	if logger != nil {
		config.logger = logger
	}
	return config
}

// WithOptions 追加自定义 go-redis UniversalOptions 修改钩子，返回 Config 以便链式调用。
func (config *Config) WithOptions(fn func(*redis.UniversalOptions)) *Config {
	if fn != nil {
		config.optionHooks = append(config.optionHooks, fn)
	}
	return config
}

func (config *Config) sanitized() Config {
	copied := *config
	if copied.Password != "" {
		copied.Password = "***"
	}
	if copied.SentinelPassword != "" {
		copied.SentinelPassword = "***"
	}
	return copied
}

func (config *Config) buildTLSConfig() (*tls.Config, error) {
	if !config.EnableTLS && config.TLSCACertFile == "" && config.TLSCertFile == "" && config.TLSKeyFile == "" && !config.TLSInsecureSkipVerify {
		return nil, nil
	}
	if (config.TLSCertFile != "") != (config.TLSKeyFile != "") {
		return nil, errors.New("redis tlsCertFile and tlsKeyFile must both be provided")
	}
	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: config.TLSInsecureSkipVerify,
	}
	if config.TLSCACertFile != "" {
		cert, err := os.ReadFile(config.TLSCACertFile)
		if err != nil {
			return nil, err
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(cert) {
			return nil, errors.New("invalid redis CA certificate PEM")
		}
		tlsCfg.RootCAs = pool
	}
	if config.TLSCertFile != "" && config.TLSKeyFile != "" {
		pair, err := tls.LoadX509KeyPair(config.TLSCertFile, config.TLSKeyFile)
		if err != nil {
			return nil, err
		}
		tlsCfg.Certificates = []tls.Certificate{pair}
	}
	return tlsCfg, nil
}

func NewRedis(name string) *Client {
	return StdConfig(name).MustSingleton()
}
