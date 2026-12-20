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
	"strings"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type (
	DB    = gorm.DB
	Model = gorm.Model
)

var (
	// ErrRecordNotFound record not found error.
	ErrRecordNotFound = gorm.ErrRecordNotFound
)

func open(options *Config) (*gorm.DB, error) {
	var inner *gorm.DB
	var err error

	dsn, err := parseDSN(options.DSN)
	if err != nil {
		return nil, err
	}

	// 拷贝 gorm.Config，避免 gorm.Open 原地修改调用方持有配置导致重试污染或并发竞态。
	gormCfg := options.gormConfig

	// 根据DSN前缀判断数据库类型
	switch detectDSNType(options.DSN) {
	case DSNTypePostgres:
		// PostgreSQL
		inner, err = gorm.Open(postgres.Open(options.DSN), &gormCfg)
	case DSNTypeSQLite:
		// SQLite（纯 Go 驱动，无需 CGO）
		inner, err = gorm.Open(sqlite.Open(driverDSN(options.DSN)), &gormCfg)
	default:
		// 默认使用 MySQL
		inner, err = gorm.Open(mysql.Open(options.DSN), &gormCfg)
	}

	if err != nil {
		return nil, err
	}

	// inner.(options.Debug)
	// 设置默认连接配置
	db, err := inner.DB()
	if err != nil {
		return nil, err
	}

	db.SetMaxIdleConns(options.MaxIdleConns)
	db.SetMaxOpenConns(options.MaxOpenConns)

	if options.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(options.ConnMaxLifetime)
	}
	if options.ConnMaxIdleTime > 0 {
		db.SetConnMaxIdleTime(options.ConnMaxIdleTime)
	}

	// 开启 debug
	if options.Debug {
		inner = inner.Debug()
	}

	cfgSnapshot := *options
	if err := registerInterceptor(inner, dsn, &cfgSnapshot, metricInterceptor()); err != nil {
		_ = db.Close()
		return nil, err
	}

	return inner, nil
}

// knownErrorPrefixes 用于把错误信息收敛到有限的指标标签，避免 Prometheus 基数爆炸
var knownErrorPrefixes = []string{
	"record not found", "Error", "sql:", "context", "connection", "dial", "invalid", "mysql", "sqlite", "postgres",
}

// 收敛status，避免prometheus日志太多
func getStatement(err string) string {
	lower := strings.ToLower(err)
	// dial 错误通常携带目标 IP:port，统一收敛为 "dial" 防止基数爆炸。
	if strings.HasPrefix(lower, "dial ") || strings.HasPrefix(lower, "dial:") || lower == "dial" {
		return "dial"
	}
	for _, prefix := range knownErrorPrefixes {
		if strings.HasPrefix(lower, strings.ToLower(prefix)) {
			if idx := strings.Index(err, ":"); idx > 0 {
				return err[:idx]
			}
			return prefix
		}
	}
	return "Unknown"
}

type processor interface {
	Get(name string) func(*gorm.DB)
	Replace(name string, handler func(*gorm.DB)) error
}

func registerInterceptor(db *gorm.DB, dsn *DSN, options *Config, interceptors ...Interceptor) error {
	var processors = []struct {
		Name      string
		Processor processor
	}{
		{"gorm:create", db.Callback().Create()},
		{"gorm:query", db.Callback().Query()},
		{"gorm:delete", db.Callback().Delete()},
		{"gorm:update", db.Callback().Update()},
		{"gorm:row", db.Callback().Row()},
		{"gorm:raw", db.Callback().Raw()},
	}

	for _, interceptor := range interceptors {
		for _, processor := range processors {
			handler := processor.Processor.Get(processor.Name)
			if handler == nil {
				continue
			}
			handler = interceptor(dsn, processor.Name, options, handler)

			if err := processor.Processor.Replace(processor.Name, handler); err != nil {
				return err
			}
		}
	}
	return nil
}
