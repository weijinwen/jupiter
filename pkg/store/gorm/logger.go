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
	"database/sql/driver"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxSQLArgLogBytes = 256
	maxSQLLogBytes    = 4096
)

// hasNumericPlaceholder 判断 SQL 中引号之外是否存在 $n 占位符。
func hasNumericPlaceholder(sql string) bool {
	var quote byte
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(sql) {
				i++
				continue
			}
			if c == quote {
				if i+1 < len(sql) && sql[i+1] == quote {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '$' && i+1 < len(sql) && sql[i+1] >= '0' && sql[i+1] <= '9' {
			j := i + 1
			for j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
				j++
			}
			if j == len(sql) || !isWord(sql[j]) {
				return true
			}
			i = j - 1
		}
	}
	return false
}

// truncateUTF8 按 UTF-8 字符边界截断字符串，避免切碎多字节字符。
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "...(truncated)"
}

func formatSQLArg(value any) string {
	indirectValue := reflect.Indirect(reflect.ValueOf(value))
	if !indirectValue.IsValid() {
		return "NULL"
	}
	value = indirectValue.Interface()
	switch v := value.(type) {
	case time.Time:
		return fmt.Sprintf("'%v'", v.Format("2006-01-02 15:04:05"))
	case []byte:
		if str := string(v); isPrintable(str) {
			return fmt.Sprintf("'%s'", truncateUTF8(str, maxSQLArgLogBytes))
		}
		return "'<binary>'"
	case driver.Valuer:
		if dv, err := v.Value(); err == nil && dv != nil {
			return fmt.Sprintf("'%s'", truncateUTF8(fmt.Sprint(dv), maxSQLArgLogBytes))
		}
		return "NULL"
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, bool:
		return fmt.Sprintf("%v", v)
	default:
		return fmt.Sprintf("'%s'", truncateUTF8(fmt.Sprint(v), maxSQLArgLogBytes))
	}
}

// from gorm.LogFormatter
func bindSQL(oriSql string, args []any) string {
	formattedValues := make([]string, len(args))
	for i, value := range args {
		formattedValues[i] = formatSQLArg(value)
	}

	useNumeric := hasNumericPlaceholder(oriSql)
	var b strings.Builder
	b.Grow(len(oriSql) + len(args)*8)

	argIdx := 0
	var quote byte
	for i := 0; i < len(oriSql); i++ {
		if b.Len() >= maxSQLLogBytes {
			return truncateUTF8(b.String(), maxSQLLogBytes)
		}
		c := oriSql[i]
		if quote != 0 {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(oriSql) {
				i++
				b.WriteByte(oriSql[i])
				continue
			}
			if c == quote {
				if i+1 < len(oriSql) && oriSql[i+1] == quote {
					i++
					b.WriteByte(oriSql[i])
					continue
				}
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			b.WriteByte(c)
			continue
		}
		if useNumeric && c == '$' && i+1 < len(oriSql) && oriSql[i+1] >= '0' && oriSql[i+1] <= '9' {
			j := i + 1
			for j < len(oriSql) && oriSql[j] >= '0' && oriSql[j] <= '9' {
				j++
			}
			// 若紧跟标识符字符则不是独立 $n 占位符。
			if j == len(oriSql) || !isWord(oriSql[j]) {
				if idx, err := strconv.Atoi(oriSql[i+1 : j]); err == nil && idx >= 1 && idx <= len(formattedValues) {
					b.WriteString(formattedValues[idx-1])
					i = j - 1
					continue
				}
			}
			b.WriteString(oriSql[i:j])
			i = j - 1
			continue
		}
		if !useNumeric && c == '?' && argIdx < len(formattedValues) {
			b.WriteString(formattedValues[argIdx])
			argIdx++
			continue
		}
		b.WriteByte(c)
	}
	return truncateUTF8(b.String(), maxSQLLogBytes)
}

func isPrintable(s string) bool {
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}
