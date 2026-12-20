package gorm

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pressly/goose/v3"
)

const migrationTemplate = `-- +goose Up
-- TODO: write the forward migration here.

-- +goose Down
-- TODO: write the rollback here.
`

var migrationName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`)
var createMu sync.Mutex

// CreateSQLMigration 在 migrationDir 中独占创建文件，不连接数据库。
func CreateSQLMigration(name, description string) (string, error) {
	if !migrationName.MatchString(description) {
		return "", errors.New("expected a migration name like create_users")
	}
	if _, ok := sqlMigrations.get(name); ok {
		return "", fmt.Errorf("%s uses an explicit filesystem; create files in its source directory", name)
	}
	cfg, err := stdConfigWithError(name)
	if err != nil {
		return "", err
	}
	dir := cfg.MigrationDir
	if dir == "" {
		return "", fmt.Errorf("migrationDir missing for %s", name)
	}
	createMu.Lock()
	defer createMu.Unlock()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	stamp := time.Now().UTC().Truncate(time.Second)
	used := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		prefix, suffix, _ := strings.Cut(entry.Name(), "_")
		if strings.EqualFold(suffix, description+".sql") {
			return "", fmt.Errorf("migration already exists: %s", entry.Name())
		}
		used[prefix] = true
	}
	for used[stamp.Format("20060102150405")] {
		stamp = stamp.Add(time.Second)
	}
	path := filepath.Join(dir, stamp.Format("20060102150405")+"_"+description+".sql")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return "", err
	}
	_, writeErr := f.WriteString(migrationTemplate)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return "", err
	}
	return path, nil
}

type migrationFile struct {
	nonTx    bool
	version  int64
	name     string
	checksum string
}

// 预检 Goose 文件结构。SQL 语义由目标数据库判定。
func validateDirectives(data []byte) error {
	up, down, block, hasSQL := false, false, false, false
	pending := false
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(strings.TrimSpace(line), "-- +goose") && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
			return errors.New("goose directive must start in column one")
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "-- +goose") {
			tag := strings.TrimSpace(strings.TrimPrefix(line, "-- +goose"))
			switch strings.ToLower(tag) {
			case "up":
				if up {
					return errors.New("duplicate Up")
				}
				up = true
			case "down":
				if !up || down || block || pending {
					return errors.New("unexpected Down or unfinished Up")
				}
				down = true
			case "statementbegin":
				if !up || block || pending {
					return errors.New("unexpected StatementBegin")
				}
				block = true
			case "statementend":
				if !block {
					return errors.New("unmatched StatementEnd")
				}
				block = false
			case "no transaction", "envsub on", "envsub off":
			default:
				return fmt.Errorf("unknown goose directive %q", tag)
			}
			continue
		}
		if strings.HasPrefix(line, "--") {
			continue
		}
		if !up {
			return errors.New("SQL before -- +goose Up")
		}
		if !down {
			hasSQL = true
		}
		if !block {
			// 与 Goose 一样，以行末分号（可跟行注释）分隔普通语句。
			last := ""
			for field := range strings.FieldsSeq(line) {
				if strings.HasPrefix(field, "--") {
					break
				}
				last = field
			}
			pending = !strings.HasSuffix(last, ";")
		}
	}
	if !up || !hasSQL {
		return errors.New("missing or empty -- +goose Up")
	}
	if block || pending {
		return errors.New("missing StatementEnd or terminating semicolon")
	}
	return nil
}

func scanMigrationFiles(ctx context.Context, fsys fs.FS) ([]migrationFile, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	var files []migrationFile
	seen := map[int64]string{}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		// Goose 会将同目录的版本化 Go 文件视为未注册的迁移。
		if !entry.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			if _, err := goose.NumericComponent(name); err == nil {
				return nil, fmt.Errorf("unsupported Go migration in SQL directory: %s", name)
			}
		}
		if entry.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		v, err := goose.NumericComponent(name)
		if err != nil || strings.HasSuffix(name, "_.sql") {
			return nil, fmt.Errorf("invalid migration filename: %s", name)
		}
		if other := seen[v]; other != "" {
			return nil, fmt.Errorf("duplicate version %d: %s and %s", v, other, name)
		}
		seen[v] = name
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		if err := validateDirectives(data); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		_, _, nonTx := migrationSections(data)
		files = append(files, migrationFile{nonTx, v, name, fmt.Sprintf("%x", sha256.Sum256(data))})
	}
	if len(files) == 0 {
		return nil, goose.ErrNoMigrations
	}
	slices.SortFunc(files, func(a, b migrationFile) int { return cmp.Compare(a.version, b.version) })
	return files, nil
}

// ValidateSQLMigrations 只检查文件，不打开数据库连接。
func ValidateSQLMigrations(ctx context.Context, names ...string) error {
	selected, err := selectSQLMigrationNames(names)
	if err != nil {
		return err
	}
	if len(selected) == 0 {
		return errors.New("no sql migrations registered")
	}
	for _, name := range selected {
		var fsys fs.FS
		if entry, ok := sqlMigrations.get(name); ok {
			fsys = entry.fsys
		} else {
			target, err := resolveSQLMigration(name)
			if err != nil {
				return err
			}
			fsys = target.fsys
		}
		if _, err := scanMigrationFiles(ctx, fsys); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// 执行阶段对实际读取的字节复验，避免预检和执行之间文件被替换。
type verifiedFS struct {
	fs.FS
	files map[string]string
}
type verifiedFile struct {
	*bytes.Reader
	info fs.FileInfo
}

func (f *verifiedFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *verifiedFile) Close() error               { return nil }
func (f verifiedFS) Open(name string) (fs.File, error) {
	if name == "." {
		return f.FS.Open(name)
	}
	data, err := fs.ReadFile(f.FS, name)
	if err != nil {
		return nil, err
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != f.files[name] {
		return nil, fmt.Errorf("migration changed after preflight: %s", name)
	}
	info, err := fs.Stat(f.FS, name)
	if err != nil {
		return nil, err
	}
	return &verifiedFile{bytes.NewReader(data), info}, nil
}
