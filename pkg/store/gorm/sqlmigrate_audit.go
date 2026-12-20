package gorm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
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
	if err != nil {
		return err
	}
	// 历史按批次查询。SQLite 要把 schema 前缀放在索引名上。
	table := s.auditTable()
	schema, base, qualified := strings.Cut(s.Tablename(), ".")
	if !qualified {
		base = s.Tablename()
	}
	index := base + "_ab_idx"
	create := "CREATE INDEX IF NOT EXISTS "
	if s.dialect == goose.DialectMySQL {
		create = "CREATE INDEX "
	} else if s.dialect == goose.DialectSQLite3 && qualified {
		index = schema + "." + index
		table = base + "_audit"
	}
	_, err = db.ExecContext(ctx, create+index+" ON "+table+" (batch_id)")
	if s.dialect == goose.DialectMySQL && errors.Is(err, &mysqldriver.MySQLError{Number: 1061}) {
		return nil
	}
	return err
}

const auditColumns = "batch_id,version_id,filename,checksum,direction,status,duration_ms,error_message,hostname,app_version,executed_at"

func (s *checksumStore) audit(ctx context.Context, db database.DBTxConn, f migrationFile, duration time.Duration, cause error) error {
	host, _ := os.Hostname()
	status, msg := "success", ""
	if cause != nil {
		status = "failed"
		msg = strings.ToValidUTF8(strings.ReplaceAll(cause.Error(), "\x00", ""), "?")
		if runes := []rune(msg); len(runes) > 4096 {
			msg = string(runes[:4096])
		}
	}
	_, err := (singleRowDB{db}).ExecContext(ctx, "INSERT INTO "+s.auditTable()+" ("+auditColumns+") VALUES ("+s.bind(11)+")",
		s.target.batchID, f.version, f.name, f.checksum, "up", status, duration.Milliseconds(), msg, host, pkg.AppVersion(), time.Now().UnixMilli())
	return err
}

// Goose 已回滚失败的事务并归还连接。使用独立的限时上下文保留取消、超时等失败信息。
func (s *checksumStore) recordFailure(ctx context.Context, db *sql.DB, cause error) error {
	var partial *goose.PartialError
	if !errors.As(cause, &partial) || partial == nil || partial.Failed == nil || partial.Failed.Source == nil {
		return cause
	}
	src := partial.Failed.Source
	f, ok := s.files[src.Version]
	if !ok {
		f = migrationFile{version: src.Version, name: src.Path}
	}
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.audit(detached, db, f, partial.Failed.Duration, partial.Err); err != nil {
		return errors.Join(cause, fmt.Errorf("write migration failure audit: %w", err))
	}
	return cause
}
