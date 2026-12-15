package xfreecache

import (
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/coocood/freecache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/core/constant"
)

func newTestConfig() *Config {
	return &Config{
		Cache:         freecache.NewCache(int(512 * KB)),
		Expire:        time.Minute,
		DisableMetric: true,
		Name:          "test",
	}
}

func TestZeroValueCached(t *testing.T) {
	c := New[int, int](newTestConfig())
	calls := 0
	fn := func() (int, error) {
		calls++
		return 0, nil
	}

	v1, err := c.GetAndSetCacheData("key", 1, fn)
	require.NoError(t, err)
	assert.Equal(t, 0, v1)
	assert.Equal(t, 1, calls)

	v2, err := c.GetAndSetCacheData("key", 1, fn)
	require.NoError(t, err)
	assert.Equal(t, 0, v2)
	assert.Equal(t, 1, calls)
}

func TestInstancesDoNotShareCache(t *testing.T) {
	require.NoError(t, conf.LoadFromReader(strings.NewReader("[jupiter.cache]\nsize = \"512KB\"\n"), toml.Unmarshal))

	c1 := New[string, string](&Config{Expire: time.Minute, DisableMetric: true, Name: "c1"})
	c2 := New[string, string](&Config{Expire: time.Minute, DisableMetric: true, Name: "c2"})

	require.NoError(t, c1.SetCacheValue("k", "id", func() (string, error) { return "from-c1", nil }))
	assert.Equal(t, "from-c1", c1.GetCacheValue("k", "id"))
	assert.Equal(t, "", c2.GetCacheValue("k", "id"))
}

func TestConfigKeyUsesPrefix(t *testing.T) {
	constant.SetConfigPrefix("custom")
	t.Cleanup(func() { constant.SetConfigPrefix("jupiter") })

	c := StdConfig("default")
	assert.Equal(t, "default", c.Name)
}
