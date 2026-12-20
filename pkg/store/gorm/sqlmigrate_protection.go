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

func (s *checksumStore) baselineTable() string { return s.Tablename() + "_baseline" }
func (s *checksumStore) dirtyTable() string    { return s.Tablename() + "_dirty" }

func (s *checksumStore) ensureProtection(ctx context.Context, db database.DBTxConn) error {
	if _, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+s.dirtyTable()+` (
 guard_id INTEGER PRIMARY KEY, version_id BIGINT NOT NULL, batch_id VARCHAR(64) NOT NULL,
 direction VARCHAR(16) NOT NULL, filename TEXT NOT NULL, checksum VARCHAR(64) NOT NULL)`); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+s.baselineTable()+" (version_id BIGINT PRIMARY KEY)"); err != nil {
		return err
	}
	// 旧基线仅存在于审计中。逐版本保存，避免误保护后来补跑的低版本。
	query := "INSERT INTO " + s.baselineTable() + " (version_id) SELECT DISTINCT version_id FROM " + s.auditTable() + " WHERE direction='baseline' AND status='success'"
	if s.dialect == goose.DialectMySQL {
		query += " ON DUPLICATE KEY UPDATE version_id=VALUES(version_id)"
	} else {
		query += " ON CONFLICT(version_id) DO NOTHING"
	}
	if _, err := db.ExecContext(ctx, query); err != nil {
		return err
	}
	// 触发器可能静默忽略补录。旧审计还在时就报告缺失，避免误以为可以清理。
	var missing int64
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+s.auditTable()+" a WHERE a.direction='baseline' AND a.status='success' AND NOT EXISTS (SELECT 1 FROM "+s.baselineTable()+" b WHERE b.version_id=a.version_id)").Scan(&missing)
	if err != nil {
		return err
	}
	if missing != 0 {
		return errors.New("baseline backfill incomplete")
	}
	return nil
}

func (s *checksumStore) checkBaseline(ctx context.Context, db database.DBTxConn) error {
	c := s.target.change
	for _, table := range []string{s.baselineTable(), s.auditTable()} {
		query := "SELECT COALESCE(MAX(version_id),0) FROM " + table + " WHERE 1=1"
		if table == s.auditTable() {
			query += " AND direction='baseline' AND status='success'"
		}
		var args []any
		if c.command == "rollback" {
			if len(s.target.applied) == 0 {
				return goose.ErrNoNextVersion
			}
			query += " AND version_id=" + s.bind(1)
			args = append(args, s.target.applied[0])
		}
		var floor int64
		err := db.QueryRowContext(ctx, query, args...).Scan(&floor)
		// 只读预览兼容尚未升级的库。实际执行已建好两表，读取异常必须中止。
		if err != nil {
			if !s.protectionReady && isMissingMigrationTable(s.dialect, err) {
				continue
			}
			return err
		}
		if floor > 0 && (c.command == "rollback" || c.version < floor) {
			return fmt.Errorf("cannot roll back baseline version %d", floor)
		}
	}
	return nil
}

type dirtyMigration struct {
	version                          int64
	batch, direction, file, checksum string
}

func (d *dirtyMigration) err() error {
	return fmt.Errorf("dirty migration or migration in progress: %s %d %s batch=%s; verify database state before migration:repair", d.direction, d.version, d.file, d.batch)
}

func (s *checksumStore) readDirty(ctx context.Context, db database.DBTxConn) (*dirtyMigration, error) {
	var d dirtyMigration
	err := db.QueryRowContext(ctx, "SELECT version_id,batch_id,direction,filename,checksum FROM "+s.dirtyTable()+" WHERE guard_id=1").Scan(&d.version, &d.batch, &d.direction, &d.file, &d.checksum)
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
	direction := "up"
	if s.target.change.isDown() {
		direction = "down"
	}
	_, err := (singleRowDB{db}).ExecContext(ctx, "INSERT INTO "+s.dirtyTable()+" (guard_id,version_id,batch_id,direction,filename,checksum) VALUES ("+s.bind(6)+")", 1, f.version, s.target.batchID, direction, f.name, f.checksum)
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

// RepairSQLMigration 仅在人工核实并恢复到执行前状态后使用。不会执行 SQL 文件或伪造成功版本。
func RepairSQLMigration(ctx context.Context, name string, version int64, batch string) error {
	if version <= 0 || strings.TrimSpace(batch) == "" {
		return errors.New("require positive version and batch ID")
	}
	t, err := resolveSQLMigration(name)
	if err != nil {
		return err
	}
	db, dialector, err := t.openDB()
	if err != nil {
		return err
	}
	dialect, err := gooseDialect(dialector.Name())
	if err != nil {
		return err
	}
	if dialect == goose.DialectMySQL && t.opts.lock && db.Stats().MaxOpenConnections == 1 {
		db, err = openMySQLLockPool(dialector)
		if err != nil {
			return err
		}
		defer db.Close()
	}
	t.change = migrationChange{"repair", version}
	t.batchID = batch
	s, err := newChecksumStore(t, dialect)
	if err != nil {
		return err
	}
	return s.withLockedConn(ctx, db, func(ctx context.Context, conn *sql.Conn) error {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		d, err := s.readDirty(ctx, tx)
		if err != nil {
			return err
		}
		if d == nil || d.batch != batch || d.version != version {
			return errors.New("dirty migration version or batch mismatch")
		}
		if err := s.clearGuard(ctx, tx, version, batch); err != nil {
			return err
		}
		f := migrationFile{version: version, name: d.file, checksum: d.checksum}
		if err := s.audit(ctx, tx, f, 0, nil); err != nil {
			return err
		}
		return tx.Commit()
	})
}
