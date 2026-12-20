package gorm

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
)

// checksumStore 复用 Goose 的连接和事务，将校验和与对应版本一起记录。
// 已有的历史版本没有原始文件可验证，保留为 unverified。
type checksumStore struct {
	database.Store
	dialect         goose.Dialect
	table           string
	files           map[int64]migrationFile
	target          *sqlMigrationTarget
	started         time.Time
	states          map[int64]string
	remaining       []migrationFile
	armed           bool
	protectionReady bool
	needsLock       bool
	lockHeld        bool
	skipFirstList   bool
}

// 触发器可以静默忽略写入。要求每次元数据变更恰好影响一行，否则回滚当前事务。
type singleRowDB struct{ database.DBTxConn }

func (db singleRowDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	result, err := db.DBTxConn.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, fmt.Errorf("migration metadata write affected %d rows, expected 1", n)
	}
	return result, nil
}

func newChecksumStore(t *sqlMigrationTarget, dialect goose.Dialect) (*checksumStore, error) {
	name := cmp.Or(t.opts.tableName, goose.DefaultTablename)
	parts := strings.Split(name, ".")
	for _, part := range parts {
		if part == "" || !migrationName.MatchString(part) {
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
	cs := &checksumStore{Store: store, dialect: dialect, table: name + "_checksums", files: make(map[int64]migrationFile), target: t}
	for _, file := range t.files {
		cs.files[file.version] = file
	}
	return cs, nil
}

func (s *checksumStore) ensure(ctx context.Context, db database.DBTxConn) error {
	_, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+s.table+" (version_id BIGINT PRIMARY KEY, checksum VARCHAR(64) NOT NULL)")
	if err != nil {
		return err
	}
	if err := s.ensureAudit(ctx, db); err != nil {
		return err
	}
	if err := s.ensureProtection(ctx, db); err != nil {
		return err
	}
	s.protectionReady = true
	return nil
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
		return s.Store.Insert(ctx, singleRowDB{db}, req)
	}
	return s.writeMetadata(ctx, db, req.Version, true)
}

// Delete 同步移除校验和，保留独立审计历史，允许下次重新升级。
func (s *checksumStore) Delete(ctx context.Context, db database.DBTxConn, version int64) error {
	return s.writeMetadata(ctx, db, version, false)
}

func (s *checksumStore) writeMetadata(ctx context.Context, db database.DBTxConn, version int64, up bool) error {
	// NO TRANSACTION 的 SQL 已在裸连接上执行，仅对元数据写入开启事务。
	if conn, ok := db.(*sql.Conn); ok {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := s.writeMetadata(ctx, tx, version, up); err != nil {
			return err
		}
		return tx.Commit()
	}
	file, ok := s.files[version]
	if !ok {
		return fmt.Errorf("unplanned migration %d", version)
	}
	meta := singleRowDB{db}
	if up {
		if _, err := meta.ExecContext(ctx, "INSERT INTO "+s.table+" (version_id,checksum) VALUES ("+s.bind(2)+")", version, file.checksum); err != nil {
			return err
		}
		if err := s.Store.Insert(ctx, meta, database.InsertRequest{Version: version}); err != nil {
			return err
		}
	} else {
		// 引入校验和之前的版本仅有 Goose 记录。
		if s.states[version] != "unverified" {
			if _, err := meta.ExecContext(ctx, "DELETE FROM "+s.table+" WHERE version_id = "+s.bind(1), version); err != nil {
				return err
			}
		}
		if err := s.Store.Delete(ctx, meta, version); err != nil {
			return err
		}
	}
	if s.target.change.command == "baseline" {
		if _, err := meta.ExecContext(ctx, "INSERT INTO "+s.baselineTable()+" (version_id) VALUES ("+s.bind(1)+")", version); err != nil {
			return err
		}
	}
	if err := s.audit(ctx, db, file, time.Since(s.started), nil); err != nil {
		return err
	}
	// MySQL DDL 可能隐式提交，最后才释放保护标记。
	if s.target.change.command != "baseline" {
		if err := s.advanceGuard(ctx, db, version); err != nil {
			return err
		}
	}
	s.started = time.Now()
	return nil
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
	// Goose 按写入顺序倒序读取，遇到 0 即停止降级。异常历史必须在执行第一条 SQL 前拒绝。
	if len(history) > 0 && history[len(history)-1].Version != 0 {
		return nil, errors.New("migration history must start with zero version")
	}
	for i, row := range history {
		if row.Version == 0 {
			if i != len(history)-1 {
				return nil, errors.New("duplicate zero version in migration history")
			}
			continue
		}
		if _, ok := states[row.Version]; ok {
			return nil, fmt.Errorf("duplicate migration history version %d", row.Version)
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
	// Goose Up/UpTo 会先无锁调用 HasPending 触发 ListMigrations；此处只读返回，避免未持锁时抢写 _dirty。
	if s.needsLock && !s.lockHeld {
		return s.Store.ListMigrations(ctx, db)
	}
	if !s.needsLock && s.skipFirstList {
		s.skipFirstList = false
		return s.Store.ListMigrations(ctx, db)
	}
	history, err := s.Store.ListMigrations(ctx, db)
	if err != nil {
		return nil, err
	}
	if s.states, err = s.check(ctx, db, history); err != nil {
		return nil, err
	}
	// 预检之后若其他部署已修改历史，不能把 rollback 转而应用到别的版本。
	if !slices.Equal(appliedVersions(history), s.target.applied) {
		return nil, errors.New("migration history changed after preflight")
	}
	if s.target.change.isDown() {
		if err := s.checkBaseline(ctx, db); err != nil {
			return nil, err
		}
	}
	if err := s.startGuard(ctx, db); err != nil {
		return nil, err
	}
	s.started = time.Now()
	return history, nil
}

func appliedVersions(history []*database.ListMigrationsResult) []int64 {
	var versions []int64
	for _, item := range history {
		if item.Version != 0 {
			versions = append(versions, item.Version)
		}
	}
	return versions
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
	t.dirty, err = store.readDirty(ctx, db)
	if err != nil {
		return nil, err
	}
	if t.dirty != nil {
		if _, err := fmt.Fprintf(w, "[%s] %v\n", name, t.dirty.err()); err != nil {
			return nil, err
		}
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
	t.applied = appliedVersions(history)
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
