package mongox

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
)

func TestMain(m *testing.M) {
	_ = conf.LoadFromReader(bytes.NewBufferString(`
	[jupiter.mongo.demo]
		dsn = ""
		socketTimeout = "5s"
		poolLimit = 100
	`), toml.Unmarshal)
	os.Exit(m.Run())
}

func TestStdConfig(t *testing.T) {
	want := Config{
		Name:          constant.ConfigKey("mongo.demo"),
		DSN:           "",
		SocketTimeout: time.Second * 5,
		PoolLimit:     100,
	}
	got := StdConfig("demo")
	if got.Name != want.Name || got.DSN != want.DSN ||
		got.SocketTimeout != want.SocketTimeout || got.PoolLimit != want.PoolLimit {
		t.Errorf("StdConfig() = %+v, want %+v", got, want)
	}
	if got.logger == nil {
		t.Errorf("StdConfig() logger is nil")
	}
}

func TestRawConfig(t *testing.T) {
	key := constant.ConfigKey("mongo.demo")
	want := Config{
		Name:          key,
		DSN:           "",
		SocketTimeout: time.Second * 5,
		PoolLimit:     100,
	}
	got := RawConfig(key)
	if got.Name != want.Name || got.DSN != want.DSN ||
		got.SocketTimeout != want.SocketTimeout || got.PoolLimit != want.PoolLimit {
		t.Errorf("RawConfig() = %+v, want %+v", got, want)
	}
	if got.logger == nil {
		t.Errorf("RawConfig() logger is nil")
	}
}
