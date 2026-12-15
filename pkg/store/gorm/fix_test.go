package gorm

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDetectDSNType_Extra(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
		want DSNType
	}{
		{name: "postgres keyword dsn", dsn: "host=localhost user=gorm dbname=gorm port=9920 sslmode=disable TimeZone=Asia/Shanghai", want: DSNTypePostgres},
		{name: "mysql dsn with db suffix in database name", dsn: "user:pass@tcp(127.0.0.1:3306)/foo.db?charset=utf8mb4", want: DSNTypeMySQL},
		{name: "sqlite relative file", dsn: "data/app.db", want: DSNTypeSQLite},
		{name: "sqlite memory", dsn: ":memory:", want: DSNTypeSQLite},
		{name: "sqlite uri", dsn: "file:data/app.db?cache=shared", want: DSNTypeSQLite},
		{name: "postgres url", dsn: "postgres://user:pass@localhost:5432/testdb?sslmode=disable", want: DSNTypePostgres},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, detectDSNType(tt.dsn))
		})
	}
}

func TestParsePostgresKeywordDSN(t *testing.T) {
	cfg, err := parseDSN("host=localhost user=gorm password=secret dbname=gorm port=9920 sslmode=disable")
	require.NoError(t, err)
	assert.Equal(t, "localhost", cfg.Addr)
	assert.Equal(t, "gorm", cfg.User)
	assert.Equal(t, "secret", cfg.Password)
	assert.Equal(t, "gorm", cfg.DBName)
	assert.Equal(t, "9920", cfg.Params["port"])
	assert.Equal(t, "tcp", cfg.Net)
}

func TestGetStatement(t *testing.T) {
	assert.Equal(t, "record not found", getStatement("record not found"))
	assert.Equal(t, "Error 1062 (23000)", getStatement("Error 1062 (23000): Duplicate entry"))
	assert.Equal(t, "Unknown", getStatement("something else"))
}

func TestDial_OnDialErrorNonPanicReturnsNil(t *testing.T) {
	config := DefaultConfig()
	config.Name = "dial-error-test"
	config.DSN = fmt.Sprintf("file:%s/not-exist-dir/sub/test.db?mode=rw", os.TempDir())
	config.OnDialError = "error"
	config.Retry = 1
	config.RetryWaitTime = 0

	var db *DB
	require.NotPanics(t, func() {
		db = dial(config.Name, config)
	})
	assert.Nil(t, db)
}

func TestRawConfig_MissingKeyFallback(t *testing.T) {
	config := RawConfig("jupiter.database.missing-key-test")
	require.NotNil(t, config)
	assert.Equal(t, "panic", config.OnDialError)
}
