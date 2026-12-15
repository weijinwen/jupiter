package gorm

import (
	"testing"

	"github.com/go-gormigrate/gormigrate/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func newMigrateTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := open(&Config{
		Name:            "migrate-test",
		DSN:             ":memory:",
		MaxIdleConns:    1,
		MaxOpenConns:    1,
		ConnMaxLifetime: 0,
		SlowThreshold:   0,
		Retry:           0,
	})
	require.NoError(t, err)
	require.NotNil(t, db)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

type migrateUser struct {
	ID   uint `gorm:"primaryKey"`
	Name string
}

// TestGormigrateIntegration 验证 gormigrate 与包内 GORM 连接（SQLite）配合使用。
func TestGormigrateIntegration(t *testing.T) {
	db := newMigrateTestDB(t)

	migrations := []*gormigrate.Migration{
		{
			ID: "2026121601",
			Migrate: func(tx *gorm.DB) error {
				return tx.Table("migrate_users").AutoMigrate(&migrateUser{})
			},
			Rollback: func(tx *gorm.DB) error {
				return tx.Table("migrate_users").Migrator().DropTable(&migrateUser{})
			},
		},
		{
			ID: "2026121602",
			Migrate: func(tx *gorm.DB) error {
				return tx.Table("migrate_posts").AutoMigrate(&migrateUser{})
			},
			Rollback: func(tx *gorm.DB) error {
				return tx.Table("migrate_posts").Migrator().DropTable(&migrateUser{})
			},
		},
	}

	m := gormigrate.New(db, gormigrate.DefaultOptions, migrations)
	require.NoError(t, m.Migrate())
	assert.True(t, db.Migrator().HasTable("migrate_users"))
	assert.True(t, db.Migrator().HasTable("migrate_posts"))

	// 重复执行幂等
	require.NoError(t, m.Migrate())

	var count int64
	require.NoError(t, db.Table("migrations").Count(&count).Error)
	assert.EqualValues(t, 2, count)

	// 回滚最近一条迁移
	require.NoError(t, m.RollbackLast())
	assert.False(t, db.Migrator().HasTable("migrate_posts"))
	assert.True(t, db.Migrator().HasTable("migrate_users"))

	require.NoError(t, db.Table("migrations").Count(&count).Error)
	assert.EqualValues(t, 1, count)
}
