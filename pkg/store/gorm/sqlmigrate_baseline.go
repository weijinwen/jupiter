package gorm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	"github.com/pressly/goose/v3/lock"
)

// baseline 不调用 Up，不解析或执行文件中的业务语句。与 Goose 使用同样的锁和版本表。
func (s *checksumStore) baseline(ctx context.Context, db *sql.DB) error {
	return s.withLockedConn(ctx, db, func(ctx context.Context, conn *sql.Conn) error {
		prev := s.lockHeld
		s.lockHeld = true
		defer func() { s.lockHeld = prev }()
		return s.recordBaseline(ctx, conn)
	})
}

func (s *checksumStore) withLockedConn(ctx context.Context, db *sql.DB, run func(context.Context, *sql.Conn) error) (retErr error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	opts := s.target.opts
	if opts.lock {
		switch s.dialect {
		case goose.DialectPostgres:
			locker, err := lock.NewPostgresSessionLocker(opts.postgresSessionLockerOptions...)
			if err != nil {
				return err
			}
			if err := locker.SessionLock(ctx, conn); err != nil {
				return err
			}
			defer func() {
				unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migrationUnlockTimeout)
				defer cancel()
				retErr = errors.Join(retErr, locker.SessionUnlock(unlockCtx, conn))
			}()
		case goose.DialectMySQL:
			locker, err := lock.NewMySQLTableLocker(opts.mysqlLockerOptions...)
			if err != nil {
				return err
			}
			if err := locker.Lock(ctx, db); err != nil {
				return err
			}
			defer func() {
				unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migrationUnlockTimeout)
				defer cancel()
				retErr = errors.Join(retErr, locker.Unlock(unlockCtx, db))
			}()
		}
	}
	return run(ctx, conn)
}

func (s *checksumStore) recordBaseline(ctx context.Context, conn *sql.Conn) error {
	if err := s.ensure(ctx, conn); err != nil {
		return err
	}
	_, err := s.Store.ListMigrations(ctx, conn)
	missing := isMissingMigrationTable(s.dialect, err)
	if err != nil && !missing {
		return err
	}
	// MySQL DDL 隐式提交，必须先建表再开启版本登记事务。
	if missing && s.dialect == goose.DialectMySQL {
		if err := s.CreateVersionTable(ctx, conn); err != nil {
			return err
		}
		// 保留初始版本，后续登记失败时仍可安全重试。
		if err := s.Insert(ctx, conn, database.InsertRequest{Version: 0}); err != nil {
			return err
		}
		missing = false
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if missing {
		if err := s.CreateVersionTable(ctx, tx); err != nil {
			return err
		}
		if err := s.Insert(ctx, tx, database.InsertRequest{Version: 0}); err != nil {
			return err
		}
	}
	history, err := s.ListMigrations(ctx, tx)
	if err != nil {
		return err
	}
	if len(history) != 1 || history[0].Version != 0 {
		return errors.New("baseline requires only the initial zero version")
	}
	for _, file := range s.target.files {
		if file.version > s.target.change.version {
			break
		}
		// 与常规升级一样，复核预检后的文件内容。
		if _, err := fs.ReadFile(s.target.fsys, file.name); err != nil {
			return err
		}
		if err := s.Insert(ctx, tx, database.InsertRequest{Version: file.version}); err != nil {
			return &goose.PartialError{
				Failed: &goose.MigrationResult{
					Source:   &goose.Source{Version: file.version, Path: file.name, Type: goose.TypeSQL},
					Duration: time.Since(s.started),
				},
				Err: fmt.Errorf("baseline %s: %w", file.name, err),
			}
		}
	}
	return tx.Commit()
}
