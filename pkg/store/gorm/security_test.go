package gorm

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/weijinwen/jupiter/pkg/core/constant"
	"github.com/weijinwen/jupiter/pkg/core/singleton"
)

type stubLocker struct {
	lockErr     error
	locked      bool
	lockCalls   int
	unlockCalls int
	onLock      func()
	onUnlock    func()
}

func (l *stubLocker) Lock(context.Context, *sql.DB) error {
	l.lockCalls++
	if l.lockErr != nil {
		return l.lockErr
	}
	l.locked = true
	if l.onLock != nil {
		l.onLock()
	}
	return nil
}

func (l *stubLocker) Unlock(context.Context, *sql.DB) error {
	l.unlockCalls++
	l.locked = false
	if l.onUnlock != nil {
		l.onUnlock()
	}
	return nil
}

func TestMigrationNoLockHasPendingDoesNotArmDirty(t *testing.T) {
	// 场景 1：模拟 needsLock=true 的方言，在未持锁阶段调用 ListMigrations 不应写入 _dirty。
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	writeSQLMigration(t, dir, "1_init.sql", "-- +goose NO TRANSACTION\n-- +goose Up\nCREATE TABLE items(id INTEGER);\n")
	require.NoError(t, RunSQLMigrations(ctx, name))

	writeSQLMigration(t, dir, "2_next.sql", "-- +goose NO TRANSACTION\n-- +goose Up\nCREATE TABLE items2(id INTEGER);\n")
	target, err := planTarget(ctx, name, ioDiscard{})
	require.NoError(t, err)
	target.change = migrationChange{command: "run"}
	store, err := newChecksumStore(target, goose.DialectSQLite3)
	require.NoError(t, err)
	store.remaining = target.steps()
	store.needsLock = true
	store.lockHeld = false

	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, store.ensure(ctx, sqlDB))

	history, err := store.ListMigrations(ctx, sqlDB)
	require.NoError(t, err)
	require.NotEmpty(t, history)
	countRows(t, db, "versions_dirty", 0)

	// 场景 2：模拟加锁失败时 migrationTableLocker 不会标记 lockHeld，也不会调用 ensure 或 Unlock。
	locker := &stubLocker{lockErr: errors.New("lock busy")}
	wrapped := &migrationTableLocker{inner: locker, store: store}
	require.ErrorContains(t, wrapped.Lock(ctx, sqlDB), "lock busy")
	require.False(t, store.lockHeld)
	require.Equal(t, 0, locker.unlockCalls)
	countRows(t, db, "versions_dirty", 0)

	// 场景 3：模拟无锁方言（SQLite）Up 首次 HasPending 调用 ListMigrations 不提前写 _dirty。
	storeNoLock, err := newChecksumStore(target, goose.DialectSQLite3)
	require.NoError(t, err)
	storeNoLock.remaining = target.steps()
	storeNoLock.skipFirstList = true
	_, err = storeNoLock.ListMigrations(ctx, sqlDB)
	require.NoError(t, err)
	countRows(t, db, "versions_dirty", 0)
	require.False(t, storeNoLock.skipFirstList)

	// 第二次 ListMigrations（真正执行阶段）正常写入 _dirty。
	_, err = storeNoLock.ListMigrations(ctx, sqlDB)
	require.NoError(t, err)
	countRows(t, db, "versions_dirty", 1)
}

type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }

func TestMigrationTableLockerEnsureFailureUnlocks(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	writeSQLMigration(t, dir, "1_init.sql", "-- +goose Up\nCREATE TABLE t_lock(id INTEGER);\n")
	require.NoError(t, RunSQLMigrations(ctx, name))

	// 通过触发器制造 ensureProtection 回填失败。
	require.NoError(t, db.Exec("INSERT INTO versions_audit(batch_id,version_id,filename,checksum,direction,status,duration_ms,error_message,hostname,app_version,executed_at) VALUES ('b1',1,'1_init.sql','h','baseline','success',0,'','host','v',1)").Error)
	require.NoError(t, db.Exec("CREATE TRIGGER fail_backfill BEFORE INSERT ON versions_baseline BEGIN SELECT RAISE(IGNORE); END").Error)

	target, err := planTarget(ctx, name, ioDiscard{})
	require.NoError(t, err)
	store, err := newChecksumStore(target, goose.DialectSQLite3)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)

	locker := &stubLocker{}
	wrapped := &migrationTableLocker{inner: locker, store: store}
	err = wrapped.Lock(ctx, sqlDB)
	require.ErrorContains(t, err, "baseline backfill incomplete")
	require.False(t, store.lockHeld)
	require.Equal(t, 1, locker.lockCalls)
	require.Equal(t, 1, locker.unlockCalls)
}

func TestRecordFailureNilSafeAndFallbackFile(t *testing.T) {
	s := &checksumStore{files: map[int64]migrationFile{}}
	causeNil := &goose.PartialError{Err: errors.New("boom")}
	require.Same(t, causeNil, s.recordFailure(t.Context(), nil, causeNil))
}

func TestSQLRisksSecurityBoundaries(t *testing.T) {
	// 反斜杠转义绕过必须被拦截。
	risks := sqlRisks(`SELECT 'a\''; DROP TABLE users;`)
	require.Len(t, risks, 1)
	assert.Equal(t, "high", risks[0].level)
	assert.Equal(t, "DROP", risks[0].reason)

	// MySQL # 单行注释：注释内单引号不得吞掉后续高危语句，注释内关键字不得误报。
	risks = sqlRisks("# don't break\nDROP TABLE users;")
	require.Len(t, risks, 1)
	assert.Equal(t, "DROP", risks[0].reason)
	require.Empty(t, sqlRisks("# DROP TABLE users;\nSELECT 1;"))

	// PostgreSQL DO 匿名代码块内部高危语句及动态 EXECUTE 必须被拦截。
	risks = sqlRisks(`DO $$ BEGIN DROP TABLE users; END $$;`)
	require.Len(t, risks, 1)
	assert.Equal(t, "DROP", risks[0].reason)

	risks = sqlRisks(`DO $body$ BEGIN EXECUTE 'DROP TABLE users'; END $body$;`)
	require.Len(t, risks, 1)
	assert.Equal(t, "high", risks[0].level)
	assert.Equal(t, "dynamic SQL in DO block", risks[0].reason)

	// 普通美元引号字符串仍保持不误报。
	require.Empty(t, sqlRisks(`SELECT $$TRUNCATE TABLE users$$;`))
	// 触发器定义不应误报无 WHERE 的 UPDATE/DELETE。
	require.Empty(t, sqlRisks(`CREATE TRIGGER trg_u BEFORE UPDATE ON users FOR EACH ROW EXECUTE FUNCTION fn();`))
	require.Empty(t, sqlRisks(`CREATE TRIGGER trg_d AFTER INSERT OR DELETE ON users FOR EACH ROW EXECUTE FUNCTION fn();`))
	require.Empty(t, sqlRisks(`CREATE TRIGGER trg_c BEFORE UPDATE OF name ON users FOR EACH ROW EXECUTE FUNCTION fn();`))
}

func TestValidateDirectivesSecurityAndComments(t *testing.T) {
	// ENVSUB ON 必须被明确拒绝。
	_, err := scanMigrationFiles(t.Context(), fstest.MapFS{
		"1_envsub.sql": {Data: []byte("-- +goose ENVSUB ON\n-- +goose Up\nSELECT '${TABLE}';\n")},
	})
	require.ErrorContains(t, err, "ENVSUB ON")

	// ENVSUB OFF、行尾紧贴注释、行末块注释、Up 前块注释均应通过。
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"envsub off", "-- +goose ENVSUB OFF\n-- +goose Up\nSELECT 1;\n"},
		{"tight line comment", "-- +goose Up\nSELECT 1;-- ok\n"},
		{"trailing block comment", "-- +goose Up\nSELECT 1; /* ok */\n"},
		{"header block comment", "/* header\n * comment\n */\n-- +goose Up\nSELECT 1;\n"},
		{"mysql hash comment", "# file header\n-- +goose Up\nSELECT 1; # done\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, validateDirectives([]byte(tc.sql)))
		})
	}
}

func TestMigrationTableValidationAndOrder(t *testing.T) {
	resetSQLMigrationRegistry(t)
	dir := t.TempDir()
	loadMigrationTestConfigWithExtra(t, "badtbl", "file:badtbl?mode=memory&cache=shared",
		fmt.Sprintf("migrationDir = %q\nmigrationTable = \"123table\"", dir))
	writeSQLMigration(t, dir, "1_init.sql", "-- +goose Up\nSELECT 1;\n")
	db := StdConfig("badtbl").MustSingleton()
	t.Cleanup(func() { closeTestDB(t, db) })

	for _, table := range []string{"123table", "123.tbl", "schema.123tbl"} {
		_, err := newChecksumStore(&sqlMigrationTarget{opts: sqlMigrationOptions{tableName: table}}, goose.DialectSQLite3)
		require.ErrorContains(t, err, "invalid migration table")
	}

	_, err := SQLMigrationStatusAll(t.Context(), "badtbl")
	require.ErrorContains(t, err, "invalid migration table")
}

func TestCreateSQLMigrationMaxLength(t *testing.T) {
	resetSQLMigrationRegistry(t)
	dir := t.TempDir()
	loadMigrationTestConfigWithExtra(t, "maxlen", "", fmt.Sprintf("migrationDir = %q", dir))
	_, err := CreateSQLMigration("maxlen", "a"+strings.Repeat("b", 128))
	require.ErrorContains(t, err, "too long")
}

func TestDSNParsingAndSanitize(t *testing.T) {
	// MySQL query 参数包含未编码 '/'（如 loc=Asia/Shanghai）。
	cfg, err := parseDSN("root:secret@tcp(127.0.0.1:3306)/mydb?charset=utf8mb4&loc=Asia/Shanghai")
	require.NoError(t, err)
	assert.Equal(t, "mydb", cfg.DBName)
	assert.Equal(t, "Asia/Shanghai", cfg.Params["loc"])
	assert.Equal(t, "127.0.0.1:3306", cfg.Addr)

	// MySQL 密码同时包含 '/' 且 query 包含 '/'。
	cfg, err = parseDSN("root:p/ss@tcp(127.0.0.1:3306)/mydb?loc=Asia/Shanghai")
	require.NoError(t, err)
	assert.Equal(t, "p/ss", cfg.Password)
	assert.Equal(t, "mydb", cfg.DBName)
	assert.Equal(t, "Asia/Shanghai", cfg.Params["loc"])

	// PostgreSQL 关键字 DSN 带空格引号密码，保持 Addr 和 Params["port"] 兼容。
	cfg, err = parseDSN("host=localhost user=gorm password='my pass' dbname=app port=5432 sslmode=disable")
	require.NoError(t, err)
	assert.Equal(t, "localhost", cfg.Addr)
	assert.Equal(t, "my pass", cfg.Password)
	assert.Equal(t, "5432", cfg.Params["port"])
	assert.Equal(t, "app", cfg.DBName)

	// SQLite 大小写前缀剥离及含 @/ 路径识别。
	assert.Equal(t, DSNTypeSQLite, detectDSNType("SQLITE://Foo.db"))
	assert.Equal(t, "Foo.db", driverDSN("SQLITE://Foo.db"))
	assert.Equal(t, DSNTypeSQLite, detectDSNType("/tmp/user@/app.db"))
	assert.Equal(t, DSNTypeMySQL, detectDSNType("user:pass@/mydb"))

	// sanitizeDSN 脱敏验证。
	assert.Equal(t, "root:***@tcp(127.0.0.1:3306)/mydb?loc=Asia/Shanghai",
		sanitizeDSN("root:secret@tcp(127.0.0.1:3306)/mydb?loc=Asia/Shanghai"))
	assert.Equal(t, "postgres://u:xxxxx@localhost:5432/app?sslmode=disable",
		sanitizeDSN("postgres://u:mysecret@localhost:5432/app?sslmode=disable"))
	assert.Equal(t, "host=localhost password=*** dbname=app port=5432",
		sanitizeDSN("host=localhost password='my pass' dbname=app port=5432"))
	assert.Equal(t, "file:test.db?cache=shared", sanitizeDSN("file:test.db?cache=shared"))
}

func TestConfigSanitizedDoesNotMutateOriginal(t *testing.T) {
	c := DefaultConfig()
	c.DSN = "root:supersecret@tcp(127.0.0.1:3306)/db"
	s := c.sanitized()
	assert.NotContains(t, s.DSN, "supersecret")
	assert.Contains(t, c.DSN, "supersecret")
}

func TestMustSingletonConcurrentAndDefaultKey(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Name = fmt.Sprintf("concurrent-singleton-%d", time.Now().UnixNano())
	cfg.DSN = testDSN(t)
	cfg.Retry = 0

	const workers = 16
	results := make([]*DB, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx] = cfg.MustSingleton()
		}(i)
	}
	close(start)
	wg.Wait()

	require.NotNil(t, results[0])
	t.Cleanup(func() { closeDB(t, results[0]) })
	for i := 1; i < workers; i++ {
		assert.Same(t, results[0], results[i])
	}

	// 空 Name 规范化为 "default"。
	emptyCfg := DefaultConfig()
	assert.Equal(t, "default", emptyCfg.singletonKey())
	val, _ := singleton.Load(constant.ModuleStoreGorm, "default")
	assert.Nil(t, val)
}

func TestOpenDoesNotMutateGormConfigConcurrently(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Name = "concurrent-open"
	cfg.DSN = testDSN(t)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := open(cfg)
			require.NoError(t, err)
			closeDB(t, db)
		}()
	}
	wg.Wait()
	assert.Nil(t, cfg.gormConfig.Dialector)
}

func TestBindSQLPostgresAndTruncation(t *testing.T) {
	// 多参数 $1, $2, $3（且参数值本身包含 $1，不能触发反向引用展开）。
	got := bindSQL(`SELECT * FROM users WHERE a = $1 AND b = $2 AND c = $3 AND note = '$1'`, []any{"$1", "hello", 42})
	assert.Equal(t, `SELECT * FROM users WHERE a = '$1' AND b = 'hello' AND c = 42 AND note = '$1'`, got)

	// ? 跳过字符串字面量内的问号，且混合字符串 '$1' 时仍按 ? 解析。
	got = bindSQL(`SELECT '$1', 'what?' FROM users WHERE id = ? AND name = ?`, []any{7, "alice"})
	assert.Equal(t, `SELECT '$1', 'what?' FROM users WHERE id = 7 AND name = 'alice'`, got)

	// UTF-8 多字节字符截断不得产生非法 UTF-8。
	longCN := strings.Repeat("中文", 300)
	got = bindSQL(`SELECT * FROM t WHERE name = ?`, []any{longCN})
	assert.Contains(t, got, "...(truncated)")
	assert.True(t, utf8.ValidString(got))
	assert.Less(t, len(got), 400)
}

func TestGetStatementImproved(t *testing.T) {
	assert.Equal(t, "record not found", getStatement("record not found"))
	assert.Equal(t, "Error 1062 (23000)", getStatement("Error 1062 (23000): Duplicate entry"))
	assert.Equal(t, "ERROR", getStatement(`ERROR: relation "foo" does not exist (SQLSTATE 42P01)`))
	assert.Equal(t, "dial", getStatement("dial tcp 10.0.0.1:3306: i/o timeout"))
	assert.Equal(t, "Unknown", getStatement("something else"))
}

func TestDialWithRetryRespectsDialTimeout(t *testing.T) {
	// 验证 DialTimeout 设为极短时间后快速返回（不阻塞）；使用不存在的只读 SQLite 路径。
	cfg := DefaultConfig()
	cfg.Name = "timeout-test"
	cfg.DSN = fmt.Sprintf("file:%s/no-such-dir-timeout/a.db?mode=rw", t.TempDir())
	cfg.DialTimeout = 50 * time.Millisecond
	cfg.Retry = 0
	cfg.RetryWaitTime = 0

	start := time.Now()
	_, err := dialWithError(cfg.Name, cfg)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
}

// 防止 database 导入被移除（测试中使用）。
var _ database.Store = (*checksumStore)(nil)

func TestConnMaxIdleTimeAndOnDialErrorCaseInsensitive(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Name = "idle-time-test"
	cfg.DSN = testDSN(t)
	cfg.ConnMaxIdleTime = 30 * time.Second
	db, err := open(cfg)
	require.NoError(t, err)
	closeDB(t, db)

	panicCfg := DefaultConfig()
	panicCfg.Name = "panic-case-test"
	panicCfg.DSN = fmt.Sprintf("file:%s/no-such-dir-case/a.db?mode=rw", t.TempDir())
	panicCfg.OnDialError = "PANIC"
	panicCfg.Retry = 0
	panicCfg.RetryWaitTime = 0
	require.Panics(t, func() { _ = dial(panicCfg.Name, panicCfg) })

	panicCfg.OnDialError = "ERROR"
	require.NotPanics(t, func() { assert.Nil(t, dial(panicCfg.Name, panicCfg)) })
}

func TestAuditIndexesIdempotentAndHistoryLimit(t *testing.T) {
	name, db, dir := changeDB(t, "")
	ctx := t.Context()
	writeSQLMigration(t, dir, "1_a.sql", "-- +goose Up\nCREATE TABLE a(id INTEGER);\n")
	writeSQLMigration(t, dir, "2_b.sql", "-- +goose Up\nCREATE TABLE b(id INTEGER);\n")
	writeSQLMigration(t, dir, "3_c.sql", "-- +goose Up\nCREATE TABLE c(id INTEGER);\n")
	require.NoError(t, RunSQLMigrations(ctx, name))

	// 检查审计表自动创建的两个索引存在。
	rows, err := db.Raw("PRAGMA index_list('versions_audit')").Rows()
	require.NoError(t, err)
	defer rows.Close()
	indexNames := map[string]bool{}
	for rows.Next() {
		var seq, unique, partial int
		var idxName, origin string
		require.NoError(t, rows.Scan(&seq, &idxName, &unique, &origin, &partial))
		indexNames[idxName] = true
	}
	require.NoError(t, rows.Err())
	assert.True(t, indexNames["versions_ab_idx"])
	assert.True(t, indexNames["versions_ads_idx"])

	// 重复调用 ensureAudit 应幂等无错。
	target, err := resolveSQLMigration(name)
	require.NoError(t, err)
	store, err := newChecksumStore(target, goose.DialectSQLite3)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, store.ensureAudit(ctx, sqlDB))

	// limit=2 仅输出 2 条并带提示。
	var out bytes.Buffer
	require.NoError(t, runMigrationAction(ctx, &out, "history", []string{"limit=2", name}))
	assert.Equal(t, 2, strings.Count(out.String(), "batch="))
	assert.Contains(t, out.String(), "showing latest 2 records")

	// limit=0 输出全部 3 条且无截断提示。
	out.Reset()
	require.NoError(t, WriteSQLMigrationHistoryLimit(ctx, &out, 0, name))
	assert.Equal(t, 3, strings.Count(out.String(), "batch="))
	assert.NotContains(t, out.String(), "showing latest")

	// 非法 limit 应返回错误。
	require.ErrorContains(t, runMigrationAction(ctx, io.Discard, "history", []string{"limit=-1", name}), "invalid migration history limit")
	require.ErrorContains(t, runMigrationAction(ctx, io.Discard, "history", []string{"limit=abc", name}), "invalid migration history limit")
}

func TestLockPoolIfNeededPassthrough(t *testing.T) {
	name, db, _ := changeDB(t, "")
	target, err := resolveSQLMigration(name)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)

	got, cleanup, err := target.lockPoolIfNeeded(sqlDB, db.Dialector, goose.DialectSQLite3)
	require.NoError(t, err)
	assert.Same(t, sqlDB, got)
	require.NotPanics(t, cleanup)
}
