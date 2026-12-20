// Copyright 2022 Douyu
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

package gorm

import (
	"errors"
	"fmt"
	"sync"
	"time"

	cfg "github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/hooks"
	"github.com/weijinwen/jupiter/pkg/core/singleton"
	"github.com/weijinwen/jupiter/pkg/util/xdebug"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"gorm.io/gorm"
)

// StdConfig 标准配置，规范配置文件头
func StdConfig(name string) *Config {
	return RawConfig(constant.ConfigKey("database." + name))
}

// stdConfigWithError 读取指定数据库配置，配置缺失或解析失败时返回 error。
func stdConfigWithError(name string) (*Config, error) {
	key := constant.ConfigKey("database." + name)
	if !cfg.Exists(key) {
		return nil, fmt.Errorf("database config %q not found", key)
	}

	config := DefaultConfig()
	config.Name = key
	if err := decodeConfig(key, config); err != nil {
		return nil, fmt.Errorf("unmarshal database config %q: %w", key, err)
	}

	if xdebug.IsDevelopmentMode() {
		xdebug.PrettyJsonPrint(key, config.sanitized())
	}
	return config, nil
}

// decodeConfig 解析配置；缺失配置键时保持默认值（兼容 RawConfig 既有行为）。
func decodeConfig(key string, config *Config) error {
	if err := cfg.UnmarshalKey(key, &config, cfg.TagName("toml")); err != nil {
		if !errors.Is(err, cfg.ErrInvalidKey) {
			return err
		}
	}
	return nil
}

// RawConfig 传入mapstructure格式的配置
func RawConfig(key string) *Config {
	config := DefaultConfig()
	config.Name = key

	if err := decodeConfig(key, config); err != nil {
		xlog.Jupiter().Panic("unmarshal config", xlog.FieldErr(err), xlog.FieldName(key))
	}

	if xdebug.IsDevelopmentMode() {
		xdebug.PrettyJsonPrint(key, config.sanitized())
	}

	return config
}

// sanitized 返回脱敏后的配置副本，避免在日志中暴露 DSN 密码。
func (config *Config) sanitized() *Config {
	copied := *config
	copied.DSN = sanitizeDSN(copied.DSN)
	return &copied
}

// Config options
type Config struct {
	Name string
	// DSN地址:
	// MySQL: root:secret@tcp(127.0.0.1:3307)/mysql?timeout=20s&readTimeout=20s
	// PostgreSQL: postgres://user:password@host:port/dbname?sslmode=disable
	// SQLite: file:data.db?cache=shared、:memory:、data.db 或 sqlite://data.db
	DSN string `json:"dsn" toml:"dsn"`
	// Debug开关
	Debug bool `json:"debug" toml:"debug"`
	// 最大空闲连接数
	MaxIdleConns int `json:"maxIdleConns" toml:"maxIdleConns"`
	// 最大活动连接数
	MaxOpenConns int `json:"maxOpenConns" toml:"maxOpenConns"`
	// 连接的最大存活时间
	ConnMaxLifetime time.Duration `json:"connMaxLifetime" toml:"connMaxLifetime"`
	// 空闲连接最大存活时间
	ConnMaxIdleTime time.Duration `json:"connMaxIdleTime" toml:"connMaxIdleTime"`
	// 创建连接的错误级别，=panic时，如果创建失败，立即panic
	OnDialError string `json:"level" toml:"level"`
	// 慢日志阈值
	SlowThreshold time.Duration `json:"slowThreshold" toml:"slowThreshold"`
	// 拨超时时间
	DialTimeout time.Duration `json:"dialTimeout" toml:"dialTimeout"`
	// Deprecated: 当前版本未生效，保留字段仅作向后兼容。
	AutoShadowTable bool `json:"autoShadowTable" toml:"autoShadowTable"`
	// 记录错误sql时,是否打印包含参数的完整sql语句
	// select * from aid = ?;
	// select * from aid = 288016;
	DetailSQL bool `json:"detailSql" toml:"detailSql"`
	// 重试次数
	Retry int `json:"retry" toml:"retry"`
	// 重试等待时间
	RetryWaitTime time.Duration `json:"retryWaitTime" toml:"retryWaitTime"`
	// 指标采集开关
	EnableMetric bool `json:"enableMetric" toml:"enableMetric"`
	// MigrationDir SQL 迁移目录，配置后无需在代码中调用 AddSQLMigrations（相对路径基于进程工作目录）
	MigrationDir string `json:"migrationDir" toml:"migrationDir"`
	// MigrationTable SQL 迁移历史记录表名，为空使用 goose 默认的 goose_db_version
	MigrationTable string `json:"migrationTable" toml:"migrationTable"`
	// MigrationLock 是否启用迁移锁，未配置时默认启用（MySQL 表锁 / PostgreSQL 会话锁）
	MigrationLock *bool `json:"migrationLock" toml:"migrationLock"`
	// MigrationVerbose 是否输出每条 SQL 迁移日志，未配置时默认开启
	MigrationVerbose *bool `json:"migrationVerbose" toml:"migrationVerbose"`
	// MigrationLint 控制 SQL 风险检查，支持 off、warn、block。
	MigrationLint string `json:"migrationLint" toml:"migrationLint"`
	// MigrationAllowOutOfOrder 是否允许补跑版本号更早但尚未执行的迁移
	MigrationAllowOutOfOrder bool `json:"migrationAllowOutOfOrder" toml:"migrationAllowOutOfOrder"`

	gormConfig gorm.Config `json:"-" toml:"-"`
}

// DefaultConfig 返回默认配置
func DefaultConfig() *Config {
	return &Config{
		DSN:             "",
		Debug:           false,
		MaxIdleConns:    10,
		MaxOpenConns:    100,
		ConnMaxLifetime: 300 * time.Second,
		OnDialError:     "panic",
		SlowThreshold:   500 * time.Millisecond,
		DialTimeout:     3 * time.Second,
		AutoShadowTable: false,
		Retry:           2,
		RetryWaitTime:   200 * time.Millisecond,
		EnableMetric:    false,
	}
}

func (config *Config) WithGormConfig(gormConfig gorm.Config) *Config {
	config.gormConfig = gormConfig

	return config
}

func (config *Config) MustBuild() *gorm.DB {
	return dial(config.Name, config)
}

var singletonMu sync.Mutex

func (config *Config) singletonKey() string {
	if config.Name == "" {
		return "default"
	}
	return config.Name
}

func registerDBCloseHook(db *gorm.DB) {
	if db == nil {
		return
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return
	}
	hooks.Register(hooks.Stage_AfterStop, func() {
		_ = sqlDB.Close()
	})
}

func (config *Config) MustSingleton() *gorm.DB {
	key := config.singletonKey()
	if val, ok := singleton.Load(constant.ModuleStoreGorm, key); ok && val != nil {
		return val.(*gorm.DB)
	}

	singletonMu.Lock()
	defer singletonMu.Unlock()
	if val, ok := singleton.Load(constant.ModuleStoreGorm, key); ok && val != nil {
		return val.(*gorm.DB)
	}

	db := dial(key, config)
	if db != nil {
		singleton.Store(constant.ModuleStoreGorm, key, db)
		registerDBCloseHook(db)
	}
	return db
}

// singletonWithError 获取或创建数据库单例，失败时返回 error 而不是 panic。
func (config *Config) singletonWithError() (*gorm.DB, error) {
	key := config.singletonKey()
	if val, ok := singleton.Load(constant.ModuleStoreGorm, key); ok && val != nil {
		return val.(*gorm.DB), nil
	}

	singletonMu.Lock()
	defer singletonMu.Unlock()
	if val, ok := singleton.Load(constant.ModuleStoreGorm, key); ok && val != nil {
		return val.(*gorm.DB), nil
	}

	db, err := dialWithError(key, config)
	if err != nil {
		return nil, err
	}
	if db != nil {
		singleton.Store(constant.ModuleStoreGorm, key, db)
		registerDBCloseHook(db)
	}
	return db, nil
}
