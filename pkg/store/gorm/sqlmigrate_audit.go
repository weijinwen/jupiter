package gorm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	"github.com/weijinwen/jupiter/pkg"
)

func (s *checksumStore) bind(count int) string {
	args := make([]string, count)
	for i := range args {
		args[i] = "?"
		if s.dialect == goose.DialectPostgres {
			args[i] = "$" + strconv.Itoa(i+1)
		}
	}
	return strings.Join(args, ",")
}

func (s *checksumStore) auditTable() string { return s.Tablename() + "_audit" }

func (s *checksumStore) ensureAudit(ctx context.Context, db database.DBTxConn) error {
	id := "INTEGER PRIMARY KEY AUTOINCREMENT"
	switch s.dialect {
	case goose.DialectMySQL:
		id = "BIGINT AUTO_INCREMENT PRIMARY KEY"
	case goose.DialectPostgres:
		id = "BIGSERIAL PRIMARY KEY"
	}
	_, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+s.auditTable()+" (id "+id+`,
 batch_id VARCHAR(64) NOT NULL, version_id BIGINT NOT NULL, filename TEXT NOT NULL,
 checksum VARCHAR(64) NOT NULL, direction VARCHAR(16) NOT NULL, status VARCHAR(16) NOT NULL,
 duration_ms BIGINT NOT NULL, error_message TEXT NOT NULL, hostname TEXT NOT NULL,
 app_version TEXT NOT NULL, executed_at BIGINT NOT NULL)`)
	return err
}

const auditColumns = "batch_id,version_id,filename,checksum,direction,status,duration_ms,error_message,hostname,app_version,executed_at"

func (s *checksumStore) audit(ctx context.Context, db database.DBTxConn, f migrationFile, duration time.Duration, cause error) error {
	host, _ := os.Hostname()
	direction := "up"
	if s.target.change.isDown() {
		direction = "down"
	} else if s.target.change.command == "baseline" {
		direction = "baseline"
	}
	status, msg := "success", ""
	if cause != nil {
		status = "failed"
		msg = strings.ToValidUTF8(strings.ReplaceAll(cause.Error(), "\x00", ""), "?")
		if runes := []rune(msg); len(runes) > 4096 {
			msg = string(runes[:4096])
		}
	}
	_, err := (singleRowDB{db}).ExecContext(ctx, "INSERT INTO "+s.auditTable()+" ("+auditColumns+") VALUES ("+s.bind(11)+")",
		s.target.batchID, f.version, f.name, f.checksum, direction, status, duration.Milliseconds(), msg, host, pkg.AppVersion(), time.Now().UnixMilli())
	return err
}

// Goose 已回滚失败的事务并归还连接。使用独立的限时上下文保留取消、超时等失败信息。
func (s *checksumStore) recordFailure(ctx context.Context, db *sql.DB, cause error) error {
	var partial *goose.PartialError
	if !errors.As(cause, &partial) {
		return cause
	}
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.audit(detached, db, s.files[partial.Failed.Source.Version], partial.Failed.Duration, partial.Err); err != nil {
		return errors.Join(cause, fmt.Errorf("write migration failure audit: %w", err))
	}
	return cause
}

func (s *checksumStore) checkBaseline(ctx context.Context, db database.DBTxConn) error {
	// rollback 按实际执行次序撤销，不能把基线之后补跑的低版本当作基线。
	query := "SELECT COALESCE(MAX(version_id),0) FROM " + s.auditTable() + " WHERE direction='baseline' AND status='success'"
	var args []any
	c := s.target.change
	if c.command == "rollback" {
		if len(s.target.applied) == 0 {
			return goose.ErrNoNextVersion
		}
		query += " AND version_id=" + s.bind(1)
		args = append(args, s.target.applied[0])
	}
	var floor int64
	if err := db.QueryRowContext(ctx, query, args...).Scan(&floor); err != nil {
		return err
	}
	if floor == 0 {
		return nil
	}
	if c.command == "rollback" || c.version < floor {
		return fmt.Errorf("cannot roll back baseline version %d", floor)
	}
	return nil
}

// WriteSQLMigrationVersion 按库输出最高已应用版本。未初始化的数据库显示 0。
func WriteSQLMigrationVersion(ctx context.Context, w io.Writer, names ...string) error {
	return writeMigrationReport(ctx, w, false, "", names)
}

// WriteSQLMigrationHistory 按库输出完整的审计历史，最近执行的记录优先。
func WriteSQLMigrationHistory(ctx context.Context, w io.Writer, names ...string) error {
	return writeMigrationReport(ctx, w, true, "", names)
}

// WriteSQLMigrationBatch 输出同一批次在各数据源的审计记录。
func WriteSQLMigrationBatch(ctx context.Context, w io.Writer, batchID string, names ...string) error {
	if strings.TrimSpace(batchID) == "" {
		return errors.New("empty migration batch ID")
	}
	return writeMigrationReport(ctx, w, true, batchID, names)
}

func writeMigrationReport(ctx context.Context, w io.Writer, history bool, batchID string, names []string) error {
	selected, err := selectSQLMigrationNames(names)
	if err != nil {
		return err
	}
	if w == nil {
		w = os.Stdout
	}
	if len(selected) == 0 {
		return errors.New("no sql migrations registered")
	}
	var failures []error
	for _, name := range selected {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := reportDatabase(ctx, w, history, batchID, name); err != nil {
			failures = append(failures, fmt.Errorf("database %s: %w", name, err))
		}
	}
	return errors.Join(failures...)
}

func reportDatabase(ctx context.Context, w io.Writer, history bool, batchID, name string) error {
	target, err := resolveSQLMigration(name)
	if err != nil {
		return err
	}
	db, dialector, err := target.openDB()
	if err != nil {
		return err
	}
	dialect, err := gooseDialect(dialector.Name())
	if err != nil {
		return err
	}
	s, err := newChecksumStore(target, dialect)
	if err != nil {
		return err
	}
	if !history {
		var v int64
		err = db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version_id),0) FROM "+s.Tablename()).Scan(&v)
		if err != nil && !isMissingMigrationTable(dialect, err) {
			return err
		}
		_, err = fmt.Fprintf(w, "database %s version: %d\n", name, v)
		return err
	}
	if _, err := fmt.Fprintf(w, "database %s migration history\n", name); err != nil {
		return err
	}
	query := "SELECT " + auditColumns + " FROM " + s.auditTable()
	var args []any
	if batchID != "" {
		query += " WHERE batch_id=" + s.bind(1)
		args = append(args, batchID)
	}
	rows, err := db.QueryContext(ctx, query+" ORDER BY id DESC", args...)
	if err != nil {
		if isMissingMigrationTable(dialect, err) {
			_, err = fmt.Fprintln(w, "  no migration audit records")
		}
		return err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		found = true
		var batch, file, hash, direction, status, msg, host, app string
		var version, duration, at int64
		if err := rows.Scan(&batch, &version, &file, &hash, &direction, &status, &duration, &msg, &host, &app, &at); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "  %s batch=%s %s %d %q [%s] %dms host=%q app=%q checksum=%s error=%q\n", time.UnixMilli(at).UTC().Format(time.RFC3339Nano), batch, direction, version, file, status, duration, host, app, hash, msg); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !found {
		_, err = fmt.Fprintln(w, "  no migration audit records")
	}
	return err
}
