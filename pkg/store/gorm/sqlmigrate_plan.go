package gorm

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
)

// checksumStore 复用 Goose 的连接和事务，将校验和与对应版本一起记录。
// 已有的历史版本没有原始文件可验证，保留为 unverified。
type checksumStore struct {
	database.Store
	dialect goose.Dialect
	table   string
	files   map[int64]migrationFile
}

func newChecksumStore(t *sqlMigrationTarget, dialect goose.Dialect) (*checksumStore, error) {
	name := cmp.Or(t.opts.tableName, goose.DefaultTablename)
	parts := strings.Split(name, ".")
	for _, part := range parts {
		if part == "" || !migrationName.MatchString("t"+part) {
			return nil, fmt.Errorf("invalid migration table %q", name)
		}
	}
	if len(parts) > 2 || len(parts[len(parts)-1]) > 53 {
		return nil, fmt.Errorf("invalid or too long migration table %q", name)
	}
	store, err := database.NewStore(dialect, name)
	if err != nil {
		return nil, err
	}
	cs := &checksumStore{Store: store, dialect: dialect, table: name + "_checksums", files: make(map[int64]migrationFile)}
	for _, file := range t.files {
		cs.files[file.version] = file
	}
	return cs, nil
}

func (s *checksumStore) ensure(ctx context.Context, db database.DBTxConn) error {
	_, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+s.table+" (version_id BIGINT PRIMARY KEY, checksum VARCHAR(64) NOT NULL)")
	return err
}

// 保留 Goose 对支持该能力的数据库的原生版本表探测。
func (s *checksumStore) TableExists(ctx context.Context, db database.DBTxConn) (bool, error) {
	if extended, ok := s.Store.(database.StoreExtender); ok {
		return extended.TableExists(ctx, db)
	}
	return false, errors.ErrUnsupported
}

func (s *checksumStore) Insert(ctx context.Context, db database.DBTxConn, req database.InsertRequest) error {
	if req.Version == 0 {
		return s.Store.Insert(ctx, db, req)
	}
	// NO TRANSACTION 文件已在裸连接上执行完毕，仅对两条元数据写入开启事务。
	if conn, ok := db.(*sql.Conn); ok {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := s.insertVersion(ctx, tx, req); err != nil {
			return err
		}
		return tx.Commit()
	}
	return s.insertVersion(ctx, db, req)
}

func (s *checksumStore) insertVersion(ctx context.Context, db database.DBTxConn, req database.InsertRequest) error {
	file, ok := s.files[req.Version]
	if !ok {
		return fmt.Errorf("unplanned migration %d", req.Version)
	}
	bind := "?, ?"
	if s.dialect == goose.DialectPostgres {
		bind = "$1, $2"
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO "+s.table+" (version_id,checksum) VALUES ("+bind+")", req.Version, file.checksum); err != nil {
		return err
	}
	return s.Store.Insert(ctx, db, req)
}

func (s *checksumStore) readChecksums(ctx context.Context, db database.DBTxConn) (map[int64]string, error) {
	hashes := map[int64]string{}
	rows, err := db.QueryContext(ctx, "SELECT version_id,checksum FROM "+s.table)
	if err != nil {
		if isMissingMigrationTable(s.dialect, err) {
			return hashes, nil
		}
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v int64
		var hash string
		if err := rows.Scan(&v, &hash); err != nil {
			return nil, err
		}
		hashes[v] = hash
	}
	return hashes, rows.Err()
}

func (s *checksumStore) check(ctx context.Context, db database.DBTxConn, history []*database.ListMigrationsResult) (map[int64]string, error) {
	hashes, err := s.readChecksums(ctx, db)
	if err != nil {
		return nil, err
	}
	states := map[int64]string{}
	for _, row := range history {
		if row.Version == 0 {
			continue
		}
		f, ok := s.files[row.Version]
		if !ok {
			return nil, fmt.Errorf("missing migration file for applied version %d", row.Version)
		}
		if hash, ok := hashes[row.Version]; !ok {
			states[row.Version] = "unverified"
		} else if hash != f.checksum {
			return nil, fmt.Errorf("modified migration %s: checksum mismatch", f.name)
		} else {
			states[row.Version] = "applied"
		}
	}
	for v := range hashes {
		if _, ok := states[v]; !ok {
			return nil, fmt.Errorf("checksum without migration history: %d", v)
		}
	}
	return states, nil
}

// 在 Goose 取得迁移锁后也会再次检查版本，防止并发发布绕开预检。
func (s *checksumStore) ListMigrations(ctx context.Context, db database.DBTxConn) ([]*database.ListMigrationsResult, error) {
	history, err := s.Store.ListMigrations(ctx, db)
	if err != nil {
		return nil, err
	}
	_, err = s.check(ctx, db, history)
	return history, err
}

func planTarget(ctx context.Context, name string, w io.Writer) (*sqlMigrationTarget, error) {
	t, err := resolveSQLMigration(name)
	if err != nil {
		return nil, err
	}
	t.files, err = scanMigrationFiles(ctx, t.fsys)
	if err != nil {
		return nil, err
	}
	db, dialector, err := t.openDB()
	if err != nil {
		return nil, err
	}
	dialect, err := gooseDialect(dialector.Name())
	if err != nil {
		return nil, err
	}
	store, err := newChecksumStore(t, dialect)
	if err != nil {
		return nil, err
	}
	history, err := store.Store.ListMigrations(ctx, db)
	if err != nil && !isMissingMigrationTable(dialect, err) {
		return nil, err
	}
	if err == nil && len(history) == 0 {
		return nil, fmt.Errorf("empty migration history in %s: missing zero version", store.Tablename())
	}
	states, err := store.check(ctx, db, history)
	if err != nil {
		return nil, err
	}
	var latest int64
	for v := range states {
		latest = max(latest, v)
	}
	if _, err := fmt.Fprintf(w, "database %s (dialect=%s, dir=%s)\n", name, t.dialectLabel(), t.dirLabel()); err != nil {
		return nil, err
	}
	hashes := map[string]string{}
	for _, f := range t.files {
		hashes[f.name] = f.checksum
		state := states[f.version]
		if state == "" {
			state = "pending"
			if f.version < latest {
				if !t.opts.allowOutOfOrder {
					return nil, fmt.Errorf("out-of-order migration %s below %d", f.name, latest)
				}
				state = "pending out-of-order"
			}
		}
		if _, err := fmt.Fprintf(w, "  [%s] %s\n", state, f.name); err != nil {
			return nil, err
		}
	}
	t.fsys = verifiedFS{FS: t.fsys, files: hashes}
	return t, nil
}

// WriteSQLMigrationPlan 仅查询已有历史和校验和，不建表、不加迁移锁、不执行 SQL 文件。
func WriteSQLMigrationPlan(ctx context.Context, w io.Writer, names ...string) error {
	selected, err := selectSQLMigrationNames(names)
	if err != nil {
		return err
	}
	if len(selected) == 0 {
		return errors.New("no sql migrations registered")
	}
	if w == nil {
		w = io.Discard
	}
	for _, name := range selected {
		if _, err := planTarget(ctx, name, w); err != nil {
			return fmt.Errorf("plan %s: %w", name, err)
		}
	}
	return nil
}
