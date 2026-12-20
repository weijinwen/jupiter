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
	"net/url"
	"strings"
)

// DSN ...
type DSN struct {
	User     string            // Username
	Password string            // Password (requires User)
	Net      string            // Network type
	Addr     string            // Network address (requires Net)
	DBName   string            // Database name
	Params   map[string]string // Connection parameters
}

var (
	errInvalidDSNUnescaped = errors.New("invalid DSN: did you forget to escape a param value")
	errInvalidDSNAddr      = errors.New("invalid DSN: network address not terminated (missing closing brace)")
	errInvalidDSNNoSlash   = errors.New("invalid DSN: missing the slash separating the database name")
)

// DSNType 数据库类型
type DSNType string

const (
	DSNTypeMySQL    DSNType = "mysql"
	DSNTypePostgres DSNType = "postgres"
	DSNTypeSQLite   DSNType = "sqlite"
)

// detectDSNType 根据 DSN 判断数据库类型。
//   - postgres:// / postgresql:// 前缀，或 PostgreSQL 关键字形式（host=... dbname=...）=> PostgreSQL
//   - sqlite:// 前缀、file: 前缀、:memory: 或 *.db / *.sqlite / *.sqlite3 / *.db3 结尾 => SQLite
//   - 明确带 MySQL 网络地址特征（@tcp(、@unix( 等）时优先判为 MySQL，避免库名以 .db 结尾被误判
//   - 其余 => MySQL
func detectDSNType(dsn string) DSNType {
	lower := strings.ToLower(dsn)
	switch {
	case strings.HasPrefix(lower, "postgres://"), strings.HasPrefix(lower, "postgresql://"):
		return DSNTypePostgres
	case strings.HasPrefix(lower, "sqlite://"), strings.HasPrefix(lower, "sqlite3://"),
		strings.HasPrefix(lower, "file:"),
		lower == ":memory:",
		strings.HasPrefix(lower, ":memory:?"):
		return DSNTypeSQLite
	}
	if isMySQLDSN(lower) {
		return DSNTypeMySQL
	}
	if isPostgresKeywordDSN(lower) {
		return DSNTypePostgres
	}
	switch {
	case strings.HasSuffix(lower, ".db"), strings.HasSuffix(lower, ".db3"),
		strings.HasSuffix(lower, ".sqlite"), strings.HasSuffix(lower, ".sqlite3"):
		return DSNTypeSQLite
	default:
		return DSNTypeMySQL
	}
}

// isMySQLDSN 判断是否为 MySQL 网络 DSN（tcp/unix 或带认证信息的连接串）。
func isMySQLDSN(lower string) bool {
	if strings.Contains(lower, "@tcp(") || strings.Contains(lower, "@unix(") ||
		strings.HasPrefix(lower, "tcp(") || strings.HasPrefix(lower, "unix(") {
		return true
	}
	// 无协议前缀的 MySQL 形式：user:pass@/dbname（@ 后紧跟 /）；排除本地 SQLite 文件路径（如 /tmp/user@/app.db）。
	if idx := strings.Index(lower, "@"); idx >= 0 && strings.HasPrefix(lower[idx+1:], "/") {
		if (strings.HasPrefix(lower, "/") || strings.HasPrefix(lower, "./") || strings.HasPrefix(lower, "../")) &&
			hasSQLiteSuffix(lower) {
			return false
		}
		return true
	}
	return false
}

func hasSQLiteSuffix(lower string) bool {
	base, _, _ := strings.Cut(lower, "?")
	return strings.HasSuffix(base, ".db") || strings.HasSuffix(base, ".db3") ||
		strings.HasSuffix(base, ".sqlite") || strings.HasSuffix(base, ".sqlite3")
}

// findMySQLDBSlash 定位 MySQL DSN 中分隔网络部分与库名的 '/'，跳过查询参数值中的 '/'（如 loc=Asia/Shanghai）。
func findMySQLDBSlash(dsn string) int {
	for i := len(dsn) - 1; i >= 0; i-- {
		if dsn[i] != '/' {
			continue
		}
		if i == 0 || dsn[i-1] != ')' {
			if qIdx := strings.LastIndexByte(dsn[:i], '?'); qIdx >= 0 {
				atIdx := strings.LastIndexByte(dsn[:i], '@')
				if qIdx > atIdx && strings.IndexByte(dsn[:qIdx], '/') >= 0 {
					continue
				}
			}
		}
		return i
	}
	return -1
}

// isPostgresKeywordDSN 判断是否为 libpq 关键字形式 DSN，例如 host=localhost user=gorm dbname=gorm。
func isPostgresKeywordDSN(lower string) bool {
	for _, field := range strings.Fields(lower) {
		key, _, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch key {
		case "host", "user", "password", "dbname", "port", "sslmode", "connect_timeout", "application_name":
			return true
		}
	}
	return false
}

// parseDSN parses the DSN string to a NodeConfig.
func parseDSN(dsn string) (cfg *DSN, err error) {
	switch detectDSNType(dsn) {
	case DSNTypePostgres:
		return parsePostgresDSN(dsn)
	case DSNTypeSQLite:
		return parseSQLiteDSN(dsn)
	default:
		return parseMySQLDSN(dsn)
	}
}

// parseMySQLDSN parses the MySQL DSN string to a NodeConfig.
func parseMySQLDSN(dsn string) (cfg *DSN, err error) {
	// New config with some default values
	cfg = new(DSN)

	// [user[:password]@][net[(addr)]]/dbname[?param1=value1&paramN=valueN]
	// Find the '/' separating network/address and dbname (skipping '/' in query params like loc=Asia/Shanghai).
	foundSlash := false
	if i := findMySQLDBSlash(dsn); i >= 0 {
		foundSlash = true
		var j, k int

		// left part is empty if i <= 0
		if i > 0 {
			// [username[:password]@][protocol[(address)]]
			// Find the last '@' in dsn[:i]
			for j = i; j >= 0; j-- {
				if dsn[j] == '@' {
					// username[:password]
					// Find the first ':' in dsn[:j]
					for k = 0; k < j; k++ {
						if dsn[k] == ':' {
							cfg.Password = dsn[k+1 : j]
							break
						}
					}
					cfg.User = dsn[:k]

					break
				}
			}

			// [protocol[(address)]]
			// Find the first '(' in dsn[j+1:i]
			for k = j + 1; k < i; k++ {
				if dsn[k] == '(' {
					// dsn[i-1] must be == ')' if an address is specified
					if dsn[i-1] != ')' {
						if strings.ContainsRune(dsn[k+1:i], ')') {
							return nil, errInvalidDSNUnescaped
						}
						return nil, errInvalidDSNAddr
					}
					cfg.Addr = dsn[k+1 : i-1]
					break
				}
			}
			cfg.Net = dsn[j+1 : k]
		}

		// dbname[?param1=value1&...&paramN=valueN]
		// Find the first '?' in dsn[i+1:]
		for j = i + 1; j < len(dsn); j++ {
			if dsn[j] == '?' {
				if err = parseDSNParams(cfg, dsn[j+1:]); err != nil {
					return
				}
				break
			}
		}
		cfg.DBName = dsn[i+1 : j]
	}
	if !foundSlash && len(dsn) > 0 {
		return nil, errInvalidDSNNoSlash
	}
	return
}

func parseDSNParams(cfg *DSN, params string) (err error) {
	for _, v := range strings.Split(params, "&") {
		param := strings.SplitN(v, "=", 2)
		if len(param) != 2 {
			continue
		}
		// lazy init
		if cfg.Params == nil {
			cfg.Params = make(map[string]string)
		}
		value := param[1]
		if cfg.Params[param[0]], err = url.QueryUnescape(value); err != nil {
			return
		}
	}
	return
}

// parsePostgresDSN parses the PostgreSQL DSN string to a NodeConfig.
func parsePostgresDSN(dsn string) (cfg *DSN, err error) {
	cfg = new(DSN)
	cfg.Params = make(map[string]string)
	cfg.Net = "tcp"

	lower := strings.ToLower(dsn)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		u, parseErr := url.Parse(dsn)
		if parseErr != nil {
			return nil, parseErr
		}
		if u.User != nil {
			cfg.User = u.User.Username()
			if pass, ok := u.User.Password(); ok {
				cfg.Password = pass
			}
		}
		cfg.Addr = u.Host
		cfg.DBName = strings.TrimPrefix(u.Path, "/")
		for k, values := range u.Query() {
			if len(values) > 0 {
				cfg.Params[k] = values[0]
			}
		}
		return cfg, nil
	}

	// 关键字形式：host=localhost user=gorm password='my pass' dbname=gorm port=5432 sslmode=disable
	for _, field := range splitPostgresKeywordFields(dsn) {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		key = strings.ToLower(key)
		value = unquotePostgresValue(value)
		switch key {
		case "host":
			cfg.Addr = value
		case "user":
			cfg.User = value
		case "password":
			cfg.Password = value
		case "dbname":
			cfg.DBName = value
		default:
			cfg.Params[key] = value
		}
	}
	return cfg, nil
}

// splitPostgresKeywordFields 按空白切分 libpq 关键字 DSN，支持单/双引号包裹的含空格值与转义。
func splitPostgresKeywordFields(dsn string) []string {
	var fields []string
	var quote byte
	start := -1
	for i := 0; i < len(dsn); i++ {
		c := dsn[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(dsn) {
				i++
				continue
			}
			if c == quote {
				if i+1 < len(dsn) && dsn[i+1] == quote {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			if start >= 0 {
				fields = append(fields, dsn[start:i])
				start = -1
			}
			continue
		}
		if start < 0 {
			start = i
		}
		if c == '\'' || c == '"' {
			quote = c
		}
	}
	if start >= 0 {
		fields = append(fields, dsn[start:])
	}
	return fields
}

func unquotePostgresValue(v string) string {
	if len(v) < 2 {
		return v
	}
	q := v[0]
	if (q != '\'' && q != '"') || v[len(v)-1] != q {
		return v
	}
	inner := v[1 : len(v)-1]
	var b strings.Builder
	b.Grow(len(inner))
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\\' && i+1 < len(inner) {
			i++
			b.WriteByte(inner[i])
			continue
		}
		if c == q && i+1 < len(inner) && inner[i+1] == q {
			i++
			b.WriteByte(q)
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// trimSQLitePrefix 大小写不敏感地去掉自定义的 sqlite:// / sqlite3:// 前缀。
func trimSQLitePrefix(dsn string) string {
	lower := strings.ToLower(dsn)
	switch {
	case strings.HasPrefix(lower, "sqlite3://"):
		return dsn[len("sqlite3://"):]
	case strings.HasPrefix(lower, "sqlite://"):
		return dsn[len("sqlite://"):]
	default:
		return dsn
	}
}

// sanitizeDSN 对 DSN 中的密码进行脱敏，防止开发日志或错误信息泄露凭证。
func sanitizeDSN(raw string) string {
	if raw == "" {
		return raw
	}
	switch detectDSNType(raw) {
	case DSNTypeSQLite:
		return raw
	case DSNTypePostgres:
		lower := strings.ToLower(raw)
		if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
			u, err := url.Parse(raw)
			if err != nil {
				return "<redacted>"
			}
			return u.Redacted()
		}
		fields := splitPostgresKeywordFields(raw)
		for i, field := range fields {
			key, _, ok := strings.Cut(field, "=")
			if ok && strings.EqualFold(key, "password") {
				fields[i] = key + "=***"
			}
		}
		return strings.Join(fields, " ")
	default:
		slash := findMySQLDBSlash(raw)
		if slash <= 0 {
			return raw
		}
		atIdx := strings.LastIndexByte(raw[:slash], '@')
		if atIdx <= 0 {
			return raw
		}
		colonIdx := strings.IndexByte(raw[:atIdx], ':')
		if colonIdx < 0 {
			return raw
		}
		return raw[:colonIdx+1] + "***" + raw[atIdx:]
	}
}

// parseSQLiteDSN parses the SQLite DSN string to a NodeConfig.
// SQLite 没有网络连接的概念，这里只做信息提取（DBName/Addr/Params），
// 返回的 DSN 结构仅用于指标与日志展示，原始 DSN 会原样交给驱动。
// 支持的写法：
//
//	file:data.db?cache=shared
//	data.db
//	:memory:
//	sqlite://data.db?cache=shared（自定义前缀，驱动不认，open 时会去掉）
func parseSQLiteDSN(dsn string) (cfg *DSN, err error) {
	cfg = new(DSN)
	dsn = trimSQLitePrefix(dsn)
	cfg.Net = "file"

	pathParams := dsn
	if strings.HasPrefix(dsn, "file:") {
		pathParams = strings.TrimPrefix(dsn, "file:")
		if strings.HasPrefix(pathParams, "//") {
			pathParams = pathParams[2:]
		}
	}

	if idx := strings.Index(pathParams, "?"); idx >= 0 {
		cfg.DBName = pathParams[:idx]
		if err = parseDSNParams(cfg, pathParams[idx+1:]); err != nil {
			return nil, err
		}
	} else {
		cfg.DBName = pathParams
	}

	if cfg.DBName == "" {
		cfg.DBName = "memory"
	}
	cfg.Addr = cfg.DBName

	return cfg, nil
}

// driverDSN 返回交给数据库驱动的 DSN。
// SQLite 会去掉自定义的 sqlite:// / sqlite3:// 前缀。
func driverDSN(dsn string) string {
	if detectDSNType(dsn) == DSNTypeSQLite {
		dsn = trimSQLitePrefix(dsn)
	}

	return dsn
}
