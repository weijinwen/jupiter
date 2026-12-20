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
	"time"

	prome "github.com/weijinwen/jupiter/pkg/core/metric"
	"github.com/weijinwen/jupiter/pkg/xlog"
	"gorm.io/gorm"
)

type (
	Handler     func(*gorm.DB)
	Interceptor func(dsn *DSN, op string, options *Config, next Handler) Handler
)

var errSlowCommand = errors.New("db slow command")

func metricInterceptor() Interceptor {
	return func(dsn *DSN, op string, options *Config, next Handler) Handler {
		return func(scope *gorm.DB) {
			beg := time.Now()
			next(scope)
			cost := time.Since(beg)

			// 错误日志：不受指标开关影响
			if scope.Error != nil {
				if !errors.Is(scope.Error, gorm.ErrRecordNotFound) {
					xlog.Jupiter().Error("db err", xlog.FieldErr(scope.Error), xlog.FieldName(dsn.DBName+"."+scope.Name()), xlog.FieldMethod(op))
				} else {
					xlog.Jupiter().Warn("record not found", xlog.FieldErr(scope.Error), xlog.FieldName(dsn.DBName+"."+scope.Name()), xlog.FieldMethod(op))
				}
			}

			// 指标采集
			if options.EnableMetric {
				if scope.Error != nil {
					prome.LibHandleCounter.WithLabelValues(prome.TypeMySQL, dsn.DBName+"."+scope.Name(), dsn.Addr, getStatement(scope.Error.Error())).Inc()
				} else {
					prome.LibHandleCounter.WithLabelValues(prome.TypeMySQL, dsn.DBName+"."+scope.Name(), dsn.Addr, "OK").Inc()
				}

				prome.LibHandleHistogram.WithLabelValues(prome.TypeMySQL, dsn.DBName+"."+scope.Name(), dsn.Addr).Observe(cost.Seconds())
			}

			// 慢查询日志
			if options.SlowThreshold > time.Duration(0) && options.SlowThreshold < cost {
				var extMsg string
				if scope.Statement != nil {
					extMsg = logSQL(scope.Statement.SQL.String(), scope.Statement.Vars, options.DetailSQL)
				}
				xlog.Jupiter().Error(
					"slow",
					xlog.FieldErr(errSlowCommand),
					xlog.FieldMethod(op),
					xlog.FieldExtMessage(extMsg),
					xlog.FieldAddr(dsn.Addr),
					xlog.FieldName(dsn.DBName+"."+scope.Name()),
					xlog.FieldCost(cost),
				)
			}
		}
	}
}

func logSQL(sql string, args []any, containArgs bool) string {
	if containArgs {
		return bindSQL(sql, args)
	}
	return sql
}
