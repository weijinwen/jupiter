package gorm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/pressly/goose/v3"
)

type migrationChange struct {
	command string
	version int64
}

func (c migrationChange) isDown() bool {
	return c.command == "rollback" || c.command == "down-to"
}

// RollbackSQLMigration 按实际应用次序回滚选定数据库的最后一个版本。
func RollbackSQLMigration(ctx context.Context, name string) error {
	return changeOne(ctx, name, migrationChange{command: "rollback"})
}

// UpToSQLMigration 将选定数据库升级到指定版本（含）。
func UpToSQLMigration(ctx context.Context, name string, version int64) error {
	return changeOne(ctx, name, migrationChange{"up-to", version})
}

// DownToSQLMigration 保留指定版本，回滚其后的迁移。0 表示回滚全部非基线版本。
func DownToSQLMigration(ctx context.Context, name string, version int64) error {
	return changeOne(ctx, name, migrationChange{"down-to", version})
}

// BaselineSQLMigrations 仅登记已有结构对应的版本和校验和，不执行文件中的 SQL。
func BaselineSQLMigrations(ctx context.Context, name string, version int64) error {
	return changeOne(ctx, name, migrationChange{"baseline", version})
}

func changeOne(ctx context.Context, name string, c migrationChange) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.version < 0 || (c.version == 0 && (c.command == "up-to" || c.command == "baseline")) {
		return fmt.Errorf("invalid target version %d for %s", c.version, c.command)
	}
	names, err := selectSQLMigrationNames([]string{name})
	if err != nil {
		return err
	}
	return executeMigrationChange(ctx, names, c)
}

func runMigrationAction(ctx context.Context, w io.Writer, action string, args []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch action {
	case "history":
		if len(args) > 0 {
			if id, ok := strings.CutPrefix(args[0], "batch="); ok {
				return WriteSQLMigrationBatch(ctx, w, id, args[1:]...)
			}
		}
		return WriteSQLMigrationHistory(ctx, w, args...)
	case "version":
		return WriteSQLMigrationVersion(ctx, w, args...)
	case "rollback":
		if len(args) != 1 {
			return errors.New("usage: migration:rollback <database>")
		}
		return RollbackSQLMigration(ctx, args[0])
	case "baseline", "up-to", "down-to":
		if len(args) != 2 {
			return fmt.Errorf("usage: migration:%s <version> <database>", action)
		}
		version, err := strconv.ParseUint(args[0], 10, 63)
		if err != nil {
			return fmt.Errorf("invalid migration version %q: %w", args[0], err)
		}
		return changeOne(ctx, args[1], migrationChange{action, int64(version)})
	default:
		return fmt.Errorf("unknown migration action %q", action)
	}
}

// Goose 允许空 Down 并会删除版本记录。这里要求有实际回滚语句，避免只改版本号。
var downComments = regexp.MustCompile(`(?s)/\*.*?\*/|--[^\n]*`)

func hasDownSQL(data []byte) bool {
	lines := string(data)
	for line := range strings.Lines(lines) {
		lines = lines[len(line):]
		if strings.HasPrefix(line, "-- +goose") && strings.EqualFold(strings.TrimSpace(strings.TrimPrefix(line, "-- +goose")), "down") {
			return strings.Trim(downComments.ReplaceAllString(lines, ""), " \t\n\r;") != ""
		}
	}
	return false
}

func (t *sqlMigrationTarget) validateChange(ctx context.Context) error {
	c := t.change
	if c.command == "run" {
		return nil
	}
	if c.version != 0 && !slices.ContainsFunc(t.files, func(f migrationFile) bool { return f.version == c.version }) {
		return fmt.Errorf("unknown target version %d", c.version)
	}
	switch c.command {
	case "baseline":
		if len(t.applied) > 0 {
			return errors.New("baseline requires an empty migration history")
		}
		return nil
	case "up-to":
		if len(t.applied) > 0 && slices.Max(t.applied) > c.version {
			return errors.New("up-to target is below current version")
		}
		return nil
	case "rollback":
		if len(t.applied) == 0 {
			return goose.ErrNoNextVersion
		}
	case "down-to":
		if c.version != 0 && !slices.Contains(t.applied, c.version) {
			return fmt.Errorf("target version %d is not applied", c.version)
		}
	default:
		return fmt.Errorf("unexpected migration command %q", c.command)
	}
	// Goose DownTo 遇到第一个不大于目标的版本就停止，乱序历史可能导致提前停止。
	selected := map[int64]bool{}
	reached := false
	for _, v := range t.applied {
		if v <= c.version {
			reached = true
			continue
		}
		if reached {
			return errors.New("out-of-order history prevents down-to; rollback the latest migration first")
		}
		selected[v] = true
		if c.command == "rollback" {
			break
		}
	}
	for _, f := range t.files {
		if !selected[f.version] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := fs.ReadFile(t.fsys, f.name)
		if err != nil {
			return err
		}
		if !hasDownSQL(data) {
			return fmt.Errorf("%s: missing or empty Down", f.name)
		}
	}
	return nil
}

func (t *sqlMigrationTarget) applyChange(ctx context.Context, db *sql.DB, p *goose.Provider, s *checksumStore) ([]*goose.MigrationResult, error) {
	switch t.change.command {
	case "up-to":
		return p.UpTo(ctx, t.change.version)
	case "down-to":
		return p.DownTo(ctx, t.change.version)
	case "rollback":
		result, err := p.Down(ctx)
		if err != nil {
			return nil, err
		}
		return []*goose.MigrationResult{result}, nil
	case "baseline":
		return nil, s.baseline(ctx, db)
	case "run", "":
		return p.Up(ctx)
	default:
		return nil, fmt.Errorf("unexpected migration command %q", t.change.command)
	}
}
