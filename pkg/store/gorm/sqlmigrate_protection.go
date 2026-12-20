package gorm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
)

func (s *checksumStore) dirtyTable() string { return s.Tablename() + "_dirty" }

func (s *checksumStore) ensureProtection(ctx context.Context, db database.DBTxConn) error {
	_, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+s.dirtyTable()+` (
 guard_id INTEGER PRIMARY KEY, version_id BIGINT NOT NULL, batch_id VARCHAR(64) NOT NULL,
 direction VARCHAR(16) NOT NULL, filename TEXT NOT NULL, checksum VARCHAR(64) NOT NULL)`)
	return err
}

type dirtyMigration struct {
	version                int64
	batch, direction, file string
}

func (d *dirtyMigration) err() error {
	return fmt.Errorf("dirty migration or migration in progress: %s %d %s batch=%s; verify database state and restore it before retrying", d.direction, d.version, d.file, d.batch)
}

func (s *checksumStore) readDirty(ctx context.Context, db database.DBTxConn) (*dirtyMigration, error) {
	var d dirtyMigration
	err := db.QueryRowContext(ctx, "SELECT version_id,batch_id,direction,filename FROM "+s.dirtyTable()+" WHERE guard_id=1").Scan(&d.version, &d.batch, &d.direction, &d.file)
	if errors.Is(err, sql.ErrNoRows) || !s.protectionReady && err != nil && isMissingMigrationTable(s.dialect, err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// 非事务文件和 MySQL（DDL 可能隐式提交）必须先登记。进程中断时标记保留。
// Goose 的 HasPending 和取得锁后的检查可能各读取一次版本列表。
func (s *checksumStore) startGuard(ctx context.Context, db database.DBTxConn) error {
	current, err := s.readDirty(ctx, db)
	if err != nil {
		return err
	}
	if current != nil {
		if s.armed && current.batch == s.target.batchID && len(s.remaining) > 0 && current.version == s.remaining[0].version {
			return nil
		}
		return current.err()
	}
	if s.armed {
		return errors.New("migration guard disappeared")
	}
	return s.armNext(ctx, db)
}

func (s *checksumStore) armNext(ctx context.Context, db database.DBTxConn) error {
	if len(s.remaining) == 0 {
		return nil
	}
	f := s.remaining[0]
	if !f.nonTx && s.dialect != goose.DialectMySQL {
		return nil
	}
	_, err := (singleRowDB{db}).ExecContext(ctx, "INSERT INTO "+s.dirtyTable()+" (guard_id,version_id,batch_id,direction,filename,checksum) VALUES ("+s.bind(6)+")", 1, f.version, s.target.batchID, "up", f.name, f.checksum)
	if err == nil {
		s.armed = true
	}
	return err
}

// 保护标记与版本、校验和和成功审计同步提交。下一文件启动前即有保护。
func (s *checksumStore) advanceGuard(ctx context.Context, db database.DBTxConn, version int64) error {
	if len(s.remaining) == 0 || s.remaining[0].version != version {
		return fmt.Errorf("unexpected migration step %d", version)
	}
	if s.armed {
		if err := s.clearGuard(ctx, db, version, s.target.batchID); err != nil {
			return err
		}
		s.armed = false
	}
	s.remaining = s.remaining[1:]
	return s.armNext(ctx, db)
}

func (s *checksumStore) clearGuard(ctx context.Context, db database.DBTxConn, version int64, batch string) error {
	args := strings.Split(s.bind(2), ",")
	_, err := (singleRowDB{db}).ExecContext(ctx, "DELETE FROM "+s.dirtyTable()+" WHERE guard_id=1 AND version_id="+args[0]+" AND batch_id="+args[1], version, batch)
	return err
}
