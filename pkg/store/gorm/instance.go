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
	"context"
	"errors"
	"fmt"
	"strings"

	prome "github.com/weijinwen/jupiter/pkg/core/metric"
	"github.com/weijinwen/jupiter/pkg/util/xretry"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"gorm.io/gorm"
)

// dial 返回数据库连接；按既有约定在配置错误或 OnDialError=panic 时 panic。
func dial(name string, config *Config) *gorm.DB {
	if config.DSN == "" {
		xlog.Jupiter().Panic("empty dsn", xlog.FieldName(name))
	}

	dsn, err := parseDSN(config.DSN)
	if err != nil {
		xlog.Jupiter().Panic("parse dsn", xlog.FieldName(name), xlog.FieldErr(err))
	}

	db, err := dialWithRetry(name, config, dsn)
	if err != nil {
		if strings.EqualFold(config.OnDialError, "panic") {
			xlog.Jupiter().Panic("dial database", xlog.FieldErr(err), xlog.FieldAddr(dsn.Addr), xlog.FieldName(name))
		}
		xlog.Jupiter().Error("dial database", xlog.FieldAddr(dsn.Addr), xlog.FieldErr(err), xlog.FieldName(name))
		return nil
	}

	return db
}

// dialWithError 返回数据库连接，配置错误或连接失败时返回 error 而不是 panic。
func dialWithError(name string, config *Config) (*gorm.DB, error) {
	if config.DSN == "" {
		return nil, fmt.Errorf("database %s: empty dsn", name)
	}
	dsn, err := parseDSN(config.DSN)
	if err != nil {
		return nil, fmt.Errorf("database %s: parse dsn: %w", name, err)
	}
	db, err := dialWithRetry(name, config, dsn)
	if err != nil {
		return nil, fmt.Errorf("database %s: dial database: %w", name, err)
	}
	return db, nil
}

func dialWithRetry(name string, config *Config, dsn *DSN) (*gorm.DB, error) {
	var db *gorm.DB
	err := xretry.Do(config.Retry, config.RetryWaitTime, func() error {
		opened, openErr := open(config)
		if openErr != nil {
			if config.EnableMetric {
				prome.LibHandleCounter.WithLabelValues(prome.TypeDatabase, name+".dial", dsn.Addr, getStatement(openErr.Error())).Inc()
			}
			return errors.New("dial nil: " + openErr.Error())
		}

		if opened == nil {
			if config.EnableMetric {
				prome.LibHandleCounter.WithLabelValues(prome.TypeDatabase, name+".dial", dsn.Addr, "nil db").Inc()
			}
			return errors.New("db is nil")
		}
		sql, err := opened.DB()
		if err != nil {
			if config.EnableMetric {
				prome.LibHandleCounter.WithLabelValues(prome.TypeDatabase, name+".ping", dsn.Addr, getStatement(err.Error())).Inc()
			}
			return errors.New("db " + err.Error())
		}

		pingCtx := context.Background()
		var cancel context.CancelFunc
		if config.DialTimeout > 0 {
			pingCtx, cancel = context.WithTimeout(pingCtx, config.DialTimeout)
		}
		err = sql.PingContext(pingCtx)
		if cancel != nil {
			cancel()
		}
		if err != nil {
			// 探测失败后关闭本次打开的连接，避免重试过程泄漏连接池
			_ = sql.Close()
			if config.EnableMetric {
				prome.LibHandleCounter.WithLabelValues(prome.TypeDatabase, name+".ping", dsn.Addr, getStatement(err.Error())).Inc()
			}
			return errors.New("ping " + err.Error())
		}

		db = opened
		return nil
	})
	if err != nil {
		return nil, err
	}

	return db, nil
}
