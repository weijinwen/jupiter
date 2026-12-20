package gorm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strings"

	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.uber.org/zap"
)

// WithSQLMigrationLint 设置执行时的检查策略，默认 off。lint 命令始终显示风险。
func WithSQLMigrationLint(mode string) SQLMigrationOption {
	return func(o *sqlMigrationOptions) error {
		o.lint = mode
		return o.validateLint()
	}
}

func (o sqlMigrationOptions) validateLint() error {
	switch o.lint {
	case "", "off", "warn", "block":
		return nil
	}
	return fmt.Errorf("invalid migrationLint %q", o.lint)
}

// 保留原 SQL 和 Goose 语句块，预览时不展开环境变量。
func migrationSections(data []byte) (up, down string, nonTx bool) {
	text := string(data)
	start, end, pos := 0, len(text), 0
	for line := range strings.Lines(text) {
		if strings.HasPrefix(line, "-- +goose") {
			switch strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "-- +goose"))) {
			case "up":
				start = pos + len(line)
			case "down":
				end = pos
				down = text[pos+len(line):]
			case "no transaction":
				nonTx = true
			}
		}
		pos += len(line)
	}
	return text[start:end], down, nonTx
}

type sqlRisk struct{ level, reason string }

var dollarTag = regexp.MustCompile(`^\$(?:[a-zA-Z_][a-zA-Z_0-9]*)?\$`)

// 只识别结构关键字。跳过注释、常量和带引号的标识符，子查询的 WHERE 不保护外层写入。
func sqlRisks(sql string) []sqlRisk {
	var result []sqlRisk
	add := func(level, reason string) { result = append(result, sqlRisk{level, reason}) }
	depth := 0
	previous := ""
	expectDoBody := false
	expectDoLang := false
	pending := map[int]string{}
	finish := func(d int) {
		if op := pending[d]; op != "" {
			add("high", op+" without WHERE")
			delete(pending, d)
		}
	}
	for len(sql) > 0 {
		c := sql[0]
		switch {
		case strings.HasPrefix(sql, "--"):
			_, sql, _ = strings.Cut(sql, "\n")
		case c == '#':
			_, sql, _ = strings.Cut(sql, "\n")
		case strings.HasPrefix(sql, "/*"):
			if strings.HasPrefix(sql, "/*!") {
				add("high", "executable comment")
			}
			_, sql, _ = strings.Cut(sql[2:], "*/")
		case c == '\'' || c == '"' || c == 96 || c == '[':
			allowBackslash := c == '\'' || c == '"'
			if c == '[' {
				c = ']'
			}
			sql = sql[1:]
			for len(sql) > 0 {
				x := sql[0]
				sql = sql[1:]
				if allowBackslash && x == '\\' && len(sql) > 0 {
					sql = sql[1:]
					continue
				}
				if x == c {
					if len(sql) > 0 && sql[0] == c {
						sql = sql[1:]
						continue
					}
					break
				}
			}
		case c == '$':
			if tag := dollarTag.FindString(sql); tag != "" {
				body, rest, _ := strings.Cut(sql[len(tag):], tag)
				sql = rest
				if expectDoBody {
					expectDoBody = false
					expectDoLang = false
					result = append(result, sqlRisks(body)...)
					result = append(result, scanDoBlockExecute(body)...)
				}
			} else {
				sql = sql[1:]
			}
		case c == '(':
			depth++
			sql = sql[1:]
		case c == ')':
			finish(depth)
			depth = max(0, depth-1)
			sql = sql[1:]
		case c == ';':
			previous = ""
			expectDoBody = false
			expectDoLang = false
			for d := range pending {
				finish(d)
			}
			depth = 0
			sql = sql[1:]
		case isWord(c):
			i := 1
			for i < len(sql) && isWord(sql[i]) {
				i++
			}
			word := strings.ToUpper(sql[:i])
			sql = sql[i:]
			if expectDoBody {
				if expectDoLang {
					expectDoLang = false
				} else if word == "LANGUAGE" {
					expectDoLang = true
				} else {
					expectDoBody = false
				}
			}
			switch word {
			case "DO":
				if depth == 0 {
					expectDoBody = true
					expectDoLang = false
				}
			case "DROP", "TRUNCATE":
				add("high", word)
			case "ALTER", "RENAME":
				add("medium", word)
			case "DELETE", "UPDATE":
				// 外键动作、触发器定义、锁定读和 UPSERT 不是全表更新。
				if previous == "ON" || previous == "BEFORE" || previous == "AFTER" || previous == "OR" || previous == "OF" ||
					word == "UPDATE" && (previous == "FOR" || previous == "KEY" || previous == "DO") {
					break
				}
				finish(depth)
				pending[depth] = word
			case "WHERE":
				delete(pending, depth)
			}
			previous = word
		default:
			sql = sql[1:]
		}
	}
	for d := range pending {
		finish(d)
	}
	return result
}

// scanDoBlockExecute 检查 PostgreSQL DO 匿名代码块内的动态 EXECUTE 语句。
func scanDoBlockExecute(sql string) []sqlRisk {
	var result []sqlRisk
	for len(sql) > 0 {
		c := sql[0]
		switch {
		case strings.HasPrefix(sql, "--"), c == '#':
			_, sql, _ = strings.Cut(sql, "\n")
		case strings.HasPrefix(sql, "/*"):
			_, sql, _ = strings.Cut(sql[2:], "*/")
		case c == '\'' || c == '"':
			sql = sql[1:]
			for len(sql) > 0 {
				x := sql[0]
				sql = sql[1:]
				if x == '\\' && len(sql) > 0 {
					sql = sql[1:]
					continue
				}
				if x == c {
					if len(sql) > 0 && sql[0] == c {
						sql = sql[1:]
						continue
					}
					break
				}
			}
		case c == '$':
			if tag := dollarTag.FindString(sql); tag != "" {
				_, sql, _ = strings.Cut(sql[len(tag):], tag)
			} else {
				sql = sql[1:]
			}
		case isWord(c):
			i := 1
			for i < len(sql) && isWord(sql[i]) {
				i++
			}
			if strings.ToUpper(sql[:i]) == "EXECUTE" {
				result = append(result, sqlRisk{"high", "dynamic SQL in DO block"})
			}
			sql = sql[i:]
		default:
			sql = sql[1:]
		}
	}
	return result
}

func isWord(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c >= 128
}

// WriteSQLMigrationLint 离线扫描 Up 和 Down，不打开连接。
func WriteSQLMigrationLint(ctx context.Context, w io.Writer, names ...string) error {
	if w == nil {
		w = io.Discard
	}
	selected, err := selectSQLMigrationNames(names)
	if err != nil {
		return err
	}
	if len(selected) == 0 {
		return errors.New("no sql migrations registered")
	}
	blocked := false
	for _, name := range selected {
		t, err := resolveSQLMigration(name)
		if err != nil && (t == nil || t.fsys == nil) {
			return err
		}
		if err := t.opts.validateLint(); err != nil {
			return err
		}
		files, err := scanMigrationFiles(ctx, t.fsys)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return err
			}
			data, err := fs.ReadFile(t.fsys, f.name)
			if err != nil {
				return err
			}
			if err := validateDirectives(data); err != nil {
				return fmt.Errorf("%s: %w", f.name, err)
			}
			up, down, _ := migrationSections(data)
			for i, sql := range []string{up, down} {
				dir := []string{"up", "down"}[i]
				for _, risk := range sqlRisks(sql) {
					if _, err := fmt.Fprintf(w, "%s %s %s [%s] %s\n", name, f.name, dir, risk.level, risk.reason); err != nil {
						return err
					}
					blocked = blocked || risk.level == "high" && t.opts.lint == "block"
				}
			}
		}
	}
	if blocked {
		return errors.New("high-risk SQL blocked by migrationLint")
	}
	_, err = fmt.Fprintln(w, "SQL migration lint complete")
	return err
}

func (t *sqlMigrationTarget) lintChange(ctx context.Context) error {
	if err := t.opts.validateLint(); err != nil {
		return err
	}
	if t.opts.lint == "" || t.opts.lint == "off" {
		return nil
	}
	for _, f := range t.steps() {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := fs.ReadFile(t.fsys, f.name)
		if err != nil {
			return err
		}
		sql, down, _ := migrationSections(data)
		if t.change.isDown() {
			sql = down
		}
		for _, risk := range sqlRisks(sql) {
			if risk.level == "high" && t.opts.lint == "block" {
				return fmt.Errorf("%s: high-risk SQL blocked: %s", f.name, risk.reason)
			}
			xlog.Jupiter().Warn("migration SQL risk", zap.String("database", t.name), zap.String("file", f.name), zap.String("level", risk.level), zap.String("reason", risk.reason))
		}
	}
	return nil
}
